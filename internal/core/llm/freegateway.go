package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/fantasy"
)

// Keyless free mode (free-agent.ts): without an OpenRouter key of the person's own, every request
// goes to a free gateway that holds one server-side and never receives theirs.
//
// The gateway rebuilds each request from an allowlist and serves only models its listing shows as
// free tool models, so this side sends only those fields and only those models: the listing is
// read again before a stale copy can authorize anything, the free router is resolved here to
// verified candidates rather than left to pick an unverified model, and a failure is reported as
// it is. There is no paid fallback anywhere in this file.
//
// It is its own fantasy.LanguageModel making its own HTTP calls, because the contract lives in
// what Fantasy's client hides: the install-token and allowance headers, the header that marks an
// error as the gateway's own, and the error event a stalled stream ends with.

const (
	// freeRequestsPerMinute is the per-minute ceiling free endpoints commonly enforce.
	freeRequestsPerMinute = 20
	// maxRouterAttempts bounds a router turn: it never fans out across the whole free list.
	maxRouterAttempts = 4
	// freeCatalogTimeout: the listing is a small read with its own deadline.
	freeCatalogTimeout = 15 * time.Second
	freeCatalogTTL     = 6 * time.Hour
	// freeCandidateFirstByte is how long a router candidate may stay silent while another could
	// take over. Overloaded free endpoints hang rather than refuse.
	freeCandidateFirstByte = 45 * time.Second
	// freeFitMargin is the headroom over the expected input when deciding whether a conversation
	// fits a model: code and JSON split finer than prose.
	freeFitMargin = 1.5
	// minFreeReplyTokens is the least reply room a model must have left after the input.
	minFreeReplyTokens = 1_024
	// The router's safe budgets until the listing names a model's own (model-capabilities.ts).
	freeRouterContext = 32_768
	freeRouterOutput  = 4_096
	// freeRoutableTier is the last tier the router uses while a better one is listed.
	freeRoutableTier = 2
)

// freeRouterPreference is the order the router tries candidates in within a measured fit: the
// models that finished the end-to-end test task on FreeProfilesMeasured, fastest first.
var freeRouterPreference = []string{
	"nvidia/nemotron-3.5-super-vl:free",
	"dots-studio/dots-3-note-preview:free",
	"nvidia/nemotron-3-super-120b-a12b:free",
	"cohere/north-mini-code:free",
}

var freeTiers = map[string]int{"agent": 0, "unmeasured": 1, "busy": 2, "slow": 3, "small": 4}

// freeRoutingTier is where the router puts a model, lower first; ok is false for one it never
// picks (a model OpenRouter serves only to apps it lists would refuse every turn).
func freeRoutingTier(id string) (tier int, ok bool) {
	tier, ok = freeTiers[FreeProfile(id).Fit]
	return tier, ok
}

func freeTierOrLast(id string) int {
	if tier, ok := freeRoutingTier(id); ok {
		return tier
	}
	return math.MaxInt
}

// streamClient makes the calls of the providers that speak for themselves. It has no timeout (a
// reply takes minutes; the loop's watchdog and each provider's own deadlines bound it) and follows
// no redirect, which could carry a token or a conversation to another host.
var streamClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return errors.New("redirects are not followed")
}}

// freeGateway is one gateway as this process knows it. Every model opened on it shares the pace,
// the install token, the day's count and the listing, since the gateway's limits are per install.
type freeGateway struct {
	base      string
	client    *http.Client
	get       Getter
	now       func() time.Time
	firstByte time.Duration
	pacer     *pacer
	// install, usage and health are nil in tests that leave them out: no token is sent, nothing
	// is counted, and the router keeps its static order.
	install *freeInstall
	usage   *freeUsageMeter
	health  *freeHealth

	mu      sync.Mutex
	catalog *FreeCatalog
	// refused are models the gateway answered 403 or 404 for; the router skips them from then on.
	refused   map[string]bool
	allowance *FreeAllowance
}

var (
	freeGatewaysMu sync.Mutex
	freeGateways   = map[string]*freeGateway{}
)

// freeGatewayFor is the process's one freeGateway for a gateway URL and config directory.
func freeGatewayFor(gateway, configDir string) *freeGateway {
	freeGatewaysMu.Lock()
	defer freeGatewaysMu.Unlock()
	key := gateway + "\x00" + configDir
	if gw := freeGateways[key]; gw != nil {
		return gw
	}
	gw := &freeGateway{
		base: gateway, client: streamClient, get: DefaultGetter, now: time.Now, firstByte: freeCandidateFirstByte,
		pacer:   newPacer(pacerOptions{windowCap: freeRequestsPerMinute}),
		install: &freeInstall{gateway: gateway, file: FreeInstallFile(configDir), client: streamClient, timeout: freeInstallTimeout, now: time.Now},
		usage:   &freeUsageMeter{file: FreeUsageFile(configDir), now: time.Now},
		health:  &freeHealth{file: FreeHealthFile(configDir), now: time.Now},
	}
	freeGateways[key] = gw
	return gw
}

// freeGatewayModel is one free model id on a gateway: the free router, or a pinned model.
type freeGatewayModel struct {
	gw    *freeGateway
	model string
}

// openFreeGateway opens a free model with no key, through the gateway the settings name.
func openFreeGateway(env Env, model string) (fantasy.LanguageModel, error) {
	_, gateway := FreeAccess(env)
	if gateway == "" {
		return nil, errors.New("Free mode is not configured: point ARCHYMEDES_FREE_GATEWAY_URL at a free gateway, or save your own OPENROUTER_API_KEY (friday settings). Free mode never falls back to a paid provider.")
	}
	if !IsFreeModel(model) {
		return nil, errors.New("Free mode accepts openrouter/free or an exact publisher/model:free ID; paid models are not allowed.")
	}
	return &freeGatewayModel{gw: freeGatewayFor(gateway, FreeStateDir(env)), model: model}, nil
}

// FreeAllowanceOf is where the day's allowance stood after the latest call through model's free
// gateway. ok is false for any other model, and before the gateway's first measured reply.
func FreeAllowanceOf(model fantasy.LanguageModel) (allowance FreeAllowance, ok bool) {
	m, isFree := model.(*freeGatewayModel)
	if !isFree {
		return FreeAllowance{}, false
	}
	m.gw.mu.Lock()
	defer m.gw.mu.Unlock()
	if m.gw.allowance == nil {
		return FreeAllowance{}, false
	}
	return *m.gw.allowance, true
}

// FreeLimitsOf is what a session on model should budget against: the router's safe figures,
// narrowed to a pinned model's own context and output limits once the listing has named them.
// Only ever narrowed: a model that claims more still answers through the same rationed gateway,
// and one that holds less must be budgeted as one, or the session compacts too late. ok is false
// for a model that is not on a free gateway.
func FreeLimitsOf(model fantasy.LanguageModel) (contextWindow, maxOutput int64, ok bool) {
	m, isFree := model.(*freeGatewayModel)
	if !isFree {
		return 0, 0, false
	}
	contextWindow, maxOutput = m.limits()
	return contextWindow, maxOutput, true
}

func (m *freeGatewayModel) limits() (contextWindow, maxOutput int64) {
	contextWindow, maxOutput = freeRouterContext, freeRouterOutput
	m.gw.mu.Lock()
	defer m.gw.mu.Unlock()
	if m.model == FreeRouter || m.gw.catalog == nil {
		return contextWindow, maxOutput
	}
	for _, listed := range m.gw.catalog.Models {
		if listed.ID == m.model && listed.Eligible {
			if listed.ContextWindow != nil {
				contextWindow = min(contextWindow, *listed.ContextWindow)
			}
			if listed.MaxOutput != nil {
				maxOutput = min(maxOutput, *listed.MaxOutput)
			}
		}
	}
	return contextWindow, maxOutput
}

func (m *freeGatewayModel) Model() string    { return m.model }
func (m *freeGatewayModel) Provider() string { return "free" }

func (m *freeGatewayModel) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	return nil, errors.New("the Go engine only streams free calls")
}

func (m *freeGatewayModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("structured output is not used by the Go engine")
}

func (m *freeGatewayModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("structured output is not used by the Go engine")
}

// freeError is a free-mode failure as the loop reads it.
//
// Fantasy retries by status code (408, 409, 429 and every 5xx) whatever else an error says, so a
// failure that must not be retried, the day's allowance above all, carries no status code:
// ErrorType then names the limit. One worth retrying is marked transient, and the wait the gateway
// asked for travels in the retry-after header the loop reads.
func freeError(message string, status int, retryable bool, retryAfter time.Duration, cause error) *fantasy.ProviderError {
	pe := &fantasy.ProviderError{Title: "Free", Message: message, StatusCode: status, TransientError: retryable, Cause: cause,
		ContextTooLargeErr: strings.Contains(message, "exceeds the available free model context")}
	if !retryable && pe.IsRetryable() {
		pe.StatusCode, pe.Cause = 0, nil
	}
	if retryAfter > 0 {
		pe.ResponseHeaders = map[string]string{"retry-after": strconv.FormatFloat(retryAfter.Seconds(), 'f', -1, 64)}
	}
	return pe
}

// freeCatalogNow is the gateway's listing, read again when the copy is missing, older than its
// time to live, or dated in the future.
func (gw *freeGateway) freeCatalogNow(ctx context.Context) (FreeCatalog, error) {
	now := gw.now().UnixMilli()
	gw.mu.Lock()
	cached := gw.catalog
	gw.mu.Unlock()
	if cached != nil && cached.FetchedAt <= now && now-cached.FetchedAt < freeCatalogTTL.Milliseconds() {
		return *cached, nil
	}
	fetch, cancel := context.WithTimeout(ctx, freeCatalogTimeout)
	defer cancel()
	body, err := getJSON(fetch, gw.get, gw.base+"/v1/models", nil)
	var live []FreeModel
	if err == nil {
		live, err = ParseFreeOpenRouter(body)
	}
	if err != nil {
		if ctx.Err() != nil {
			return FreeCatalog{}, ctx.Err()
		}
		// No status is invented: an unreachable gateway is a network fault, kept as the cause.
		return FreeCatalog{}, freeError("Could not verify the free model catalog. Check connectivity and retry; no inference was attempted.", 0, true, 0, err)
	}
	catalog := MergeFreeCatalog(live, nil, now, nil)
	gw.mu.Lock()
	gw.catalog = &catalog
	gw.mu.Unlock()
	return catalog, nil
}

// freeCandidate is a model to try and the reply room the conversation leaves it.
type freeCandidate struct {
	model  FreeModel
	output int64
}

// candidates are the verified models this call may go to, in the order to try them.
func (m *freeGatewayModel) candidates(catalog FreeCatalog, input, requested int64) ([]freeCandidate, error) {
	gw, router := m.gw, m.model == FreeRouter
	refuse := func(message string, status int) ([]freeCandidate, error) {
		return nil, freeError(message, status, false, 0, nil)
	}
	var pool, capable []FreeModel
	for _, listed := range catalog.Models {
		if !listed.Eligible || !IsFreeModel(listed.ID) {
			continue
		}
		tier, routable := freeRoutingTier(listed.ID)
		switch {
		case !router && listed.ID == m.model:
			pool = append(pool, listed) // pinned: honoured whatever its fit
		case router && listed.ID != FreeRouter && routable:
			pool = append(pool, listed)
			// Chat-sized and very slow models are left out while any capable one is listed: the
			// first misuse the tools after the first turn, the second spend a minute or more a turn.
			if tier <= freeRoutableTier {
				capable = append(capable, listed)
			}
		}
	}
	if len(capable) > 0 {
		pool = capable
	}
	if len(pool) == 0 {
		return refuse("No eligible free tool model is available. Run /models refresh or try again later.", http.StatusBadRequest)
	}
	_, capOutput := m.limits()
	output := min(requested, capOutput)
	for _, listed := range pool {
		if listed.MaxOutput != nil {
			output = min(output, *listed.MaxOutput)
		}
	}
	if output < 1 {
		return refuse("Free mode requires a positive output token limit", http.StatusBadRequest)
	}
	// A model fits when the input leaves it room for a useful reply, not the whole allowance: the
	// reply is cut to what is left, rather than refusing a conversation that fits.
	floor := min(output, minFreeReplyTokens)
	var fitting []FreeModel
	for _, listed := range pool {
		if listed.ContextWindow != nil && input+floor <= *listed.ContextWindow {
			fitting = append(fitting, listed)
		}
	}
	if len(fitting) == 0 {
		return refuse("The conversation exceeds the available free model context. Start a new session or select a larger free model.", http.StatusBadRequest)
	}
	if router {
		gw.mu.Lock()
		fitting = slices.DeleteFunc(fitting, func(listed FreeModel) bool { return gw.refused[listed.ID] })
		gw.mu.Unlock()
		slices.SortStableFunc(fitting, func(a, b FreeModel) int {
			if ta, tb := freeTierOrLast(a.ID), freeTierOrLast(b.ID); ta != tb {
				return ta - tb
			}
			if pa, pb := preference(a.ID), preference(b.ID); pa != pb {
				return pa - pb
			}
			if *a.ContextWindow != *b.ContextWindow {
				if *a.ContextWindow > *b.ContextWindow {
					return -1
				}
				return 1
			}
			return localeCompare(a.ID, b.ID)
		})
		// Models that have been answering lately go first; the static order breaks ties.
		if gw.health != nil {
			fitting = orderByFreeHealth(fitting, gw.health.records(), gw.now())
		}
		if len(fitting) == 0 {
			return refuse("Every free model refused this key. Choose a specific model with /model or try again later.", http.StatusForbidden)
		}
		fitting = fitting[:min(len(fitting), maxRouterAttempts)]
	}
	out := make([]freeCandidate, len(fitting))
	for i, listed := range fitting {
		out[i] = freeCandidate{model: listed, output: min(output, *listed.ContextWindow-input)}
	}
	return out, nil
}

// preference is a model's place in the router's static order; unlisted models follow.
func preference(id string) int {
	if i := slices.Index(freeRouterPreference, id); i >= 0 {
		return i
	}
	return len(freeRouterPreference)
}

// approxInputTokens is what a request's parts will take of a context window
// (approximateInputTokens in model-cost.ts).
func approxInputTokens(parts ...string) int64 {
	tokens := int64(64)
	for _, part := range parts {
		tokens += approxTextTokens(part) + 4
	}
	return tokens
}

// approxTextTokens counts by runs: words at about four characters a token (3.2 with digits or
// underscores), punctuation at one each, other scripts at 2.5 bytes, whitespace nearly free.
func approxTextTokens(text string) int64 {
	if text == "" {
		return 0
	}
	const (
		word = iota
		space
		other
	)
	kind := func(r rune) int {
		switch {
		case r < utf8.RuneSelf && (r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')):
			return word
		case unicode.IsSpace(r):
			return space
		}
		return other
	}
	var tokens int64
	runes := []rune(text)
	for start := 0; start < len(runes); {
		end, of := start+1, kind(runes[start])
		for end < len(runes) && kind(runes[end]) == of {
			end++
		}
		run := runes[start:end]
		switch of {
		case space:
			newlines := 0
			for _, r := range run {
				if r == '\n' {
					newlines++
				}
			}
			tokens += int64((newlines+1)/2 + len(run)/16)
		case word:
			per := 4.0
			if slices.ContainsFunc(run, func(r rune) bool { return r == '_' || (r >= '0' && r <= '9') }) {
				per = 3.2
			}
			tokens += max(1, int64(math.Ceil(float64(len(run))/per)))
		default:
			ascii, multibyte := 0, 0
			for _, r := range run {
				if n := utf8.RuneLen(r); n == 1 {
					ascii++
				} else {
					multibyte += n
				}
			}
			tokens += int64(ascii) + int64(math.Ceil(float64(multibyte)/2.5))
		}
		start = end
	}
	return max(1, tokens)
}

// freeRequest is the body of one chat request: exactly the fields the gateway's policy reads
// (packages/free-gateway/src/policy.ts), with the zero price cap and no fallbacks it enforces
// anyway. Sampling is never sent: each model then runs at the defaults its card lists.
func freeRequest(model string, messages, tools []map[string]any, output int64) map[string]any {
	body := map[string]any{
		"model": model, "messages": withOpenRouterCacheControl(messages, model), "max_tokens": output,
		"provider": map[string]any{"require_parameters": true, "max_price": map[string]any{"prompt": 0, "completion": 0}, "allow_fallbacks": false},
		"stream":   true, "stream_options": map[string]any{"include_usage": true},
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	return body
}

// withOpenRouterCacheControl marks the two cache breakpoints the Anthropic and Gemini families on
// OpenRouter need (they cache only where a request says): the system message, covering the tools
// and the fixed prompt, and the last user message, covering the conversation up to it. Other
// models cache a stable prefix on their own and get the messages unchanged.
func withOpenRouterCacheControl(messages []map[string]any, model string) []map[string]any {
	if !strings.HasPrefix(model, "anthropic/") && !strings.HasPrefix(model, "google/") {
		return messages
	}
	lastUser := -1
	for i, message := range messages {
		if message["role"] == "user" {
			lastUser = i
		}
	}
	out := make([]map[string]any, len(messages))
	for i, message := range messages {
		out[i] = message
		if message["role"] != "system" && i != lastUser {
			continue
		}
		marked := map[string]any{}
		for k, v := range message {
			marked[k] = v
		}
		switch content := message["content"].(type) {
		case string:
			if content == "" {
				continue
			}
			marked["content"] = []map[string]any{{"type": "text", "text": content, "cache_control": ephemeral}}
		case []map[string]any:
			last := -1
			for j, part := range content {
				if part["type"] == "text" {
					last = j
				}
			}
			if last < 0 {
				continue
			}
			parts := slices.Clone(content)
			parts[last] = map[string]any{"type": "text", "text": content[last]["text"], "cache_control": ephemeral}
			marked["content"] = parts
		default:
			continue
		}
		out[i] = marked
	}
	return out
}

// Stream checks the listing, picks the candidates, and returns a stream that tries them in order.
func (m *freeGatewayModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	gw := m.gw
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Fetched beside the catalog check; it never fails and never waits more than a few seconds.
	installed := make(chan struct{})
	go func() {
		defer close(installed)
		if gw.install != nil {
			gw.install.get(ctx)
		}
	}()
	catalog, err := gw.freeCatalogNow(ctx)
	if err != nil {
		return nil, err
	}
	messages, tools := chatMessages(call.Prompt), chatTools(call.Tools)
	messagesJSON, _ := json.Marshal(messages)
	toolsJSON, _ := json.Marshal(tools)
	// The expected count with half again for tokenizer variance. If a model still finds it too
	// long, the loop shortens the conversation and asks again.
	input := int64(math.Ceil(float64(approxInputTokens(string(messagesJSON), string(toolsJSON))) * freeFitMargin))
	requested := int64(freeRouterOutput)
	if call.MaxOutputTokens != nil {
		requested = *call.MaxOutputTokens
	}
	candidates, err := m.candidates(catalog, input, requested)
	if err != nil {
		return nil, err
	}
	<-installed
	router := m.model == FreeRouter
	return func(yield func(fantasy.StreamPart) bool) {
		// Any output at all (text, reasoning or a tool-call fragment) ends failover: the turn has
		// started, and another model would stream a second, different answer.
		streamed, stopped := false, false
		emit := func(part fantasy.StreamPart) bool {
			streamed = streamed || part.Type != fantasy.StreamPartTypeKeepalive
			stopped = stopped || !yield(part)
			return !stopped
		}
		for i, candidate := range candidates {
			last := i == len(candidates)-1
			// Paced before the candidate's deadline starts, so time spent waiting out the limiter is
			// never counted against the model.
			if err := gw.pacer.wait(ctx); err != nil {
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: err})
				return
			}
			// A short first-byte deadline only where another candidate can take over; the last (or a
			// pinned) model waits as long as the loop's watchdog lets it.
			firstByte := time.Duration(0)
			if router && !last {
				firstByte = gw.firstByte
			}
			failure := gw.attempt(ctx, candidate, messages, tools, firstByte, emit)
			if stopped {
				return
			}
			if failure == nil {
				gw.recordHealth(candidate.model.ID, "")
				gw.pacer.reportSuccess()
				return
			}
			if !gw.failover(ctx, failure, candidate.model.ID, router, streamed) || last {
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: gw.reported(ctx, failure)})
				return
			}
			if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeKeepalive}) {
				return
			}
		}
	}, nil
}

// attemptFailure is why one candidate did not answer.
type attemptFailure struct {
	// status is the HTTP status, or the one a retryable in-stream error event names; 0 when the
	// failure has none.
	status  int
	headers http.Header
	body    freeLimitBody
	// silent: nothing arrived within the candidate's first-byte deadline.
	silent bool
	// transport: no response at all (DNS, refused, reset), a network fault rather than a server's.
	transport bool
	// refusal is free mode's own word on a reply it will not accept (no measured usage, a cost).
	refusal   string
	retryable bool
	cause     error
}

// retryableUpstream are the gateway's failure types that mean "this model failed, another may not".
var retryableUpstream = []string{"upstream_timeout", "upstream_idle_timeout", "upstream_unreachable", "upstream_stream_failed"}

// attempt sends the request to one candidate and streams its reply. Tool calls are held until the
// reply is confirmed free and measured, so a call from a reply that was billed is never run.
func (gw *freeGateway) attempt(parent context.Context, candidate freeCandidate, messages, tools []map[string]any, firstByte time.Duration, emit func(fantasy.StreamPart) bool) *attemptFailure {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var silent atomic.Bool
	answered := func() {}
	if firstByte > 0 {
		deadline := time.AfterFunc(firstByte, func() { silent.Store(true); cancel() })
		defer deadline.Stop()
		answered = func() { deadline.Stop() }
	}
	broken := func(err error) *attemptFailure {
		if silent.Load() && parent.Err() == nil {
			return &attemptFailure{silent: true, cause: err}
		}
		return &attemptFailure{transport: true, cause: err}
	}
	// Read per attempt: a token an earlier attempt had rejected is not sent again.
	token := ""
	if gw.install != nil {
		token = gw.install.current()
	}
	payload, err := json.Marshal(freeRequest(candidate.model.ID, messages, tools, candidate.output))
	if err != nil {
		return &attemptFailure{refusal: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw.base+"/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return &attemptFailure{refusal: err.Error()}
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "text/event-stream")
	req.Header.Set("user-agent", UserAgent)
	if token != "" {
		req.Header.Set(freeInstallHeader, token)
	}
	resp, err := gw.client.Do(req)
	if err != nil {
		return broken(err)
	}
	defer resp.Body.Close()
	if gw.install != nil {
		gw.install.observe(resp.Header.Get(freeInstallStatusHeader), token)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return &attemptFailure{status: resp.StatusCode, headers: resp.Header, body: parseFreeLimitBody(body)}
	}
	turn := &chatTurn{}
	event, err := readChatStream(resp.Body, turn, emit, answered)
	switch {
	case err != nil:
		return broken(err)
	case event != nil:
		// A stalled or broken upstream ends the stream with an error event and a normal close.
		body := parseFreeLimitBody(event)
		failure := &attemptFailure{body: body}
		if body.retryable || slices.Contains(retryableUpstream, body.errType) {
			failure.status = http.StatusBadGateway
			if body.code >= 500 && body.code < 600 {
				failure.status = body.code
			}
		}
		return failure
	}
	reason, ok := turn.finishReason()
	if !ok || turn.usage == nil || !turn.usage.valid() {
		return &attemptFailure{} // not a reply: no finish, or no usage accounting
	}
	if cost := strings.TrimSpace(string(turn.usage.Cost)); cost != "" && cost != "null" {
		if n, err := strconv.ParseFloat(cost, 64); err != nil || n != 0 {
			return &attemptFailure{refusal: "OpenRouter reported a nonzero or invalid cost for a free request. Stopping before executing any tools.", status: http.StatusBadRequest}
		}
	}
	if turn.usage.TotalTokens == 0 {
		return &attemptFailure{refusal: "OpenRouter returned no measured token usage; free inference was not confirmed.", status: http.StatusBadGateway, retryable: true}
	}
	gw.count(turn.usage.TotalTokens, resp.Header)
	// Free models often send almost-JSON arguments; the unambiguous ones are repaired here, and the
	// rest reach the loop unchanged, which asks the model to send them again.
	for _, part := range turn.finishParts(reason, repairToolArguments) {
		if !emit(part) {
			break
		}
	}
	return nil
}

// count adds a confirmed call to the day and keeps where the allowance stands after it. The
// gateway's headers describe the day before this request.
func (gw *freeGateway) count(total int64, headers http.Header) {
	gateway, said := parseFreeAllowance(headers)
	if gw.usage == nil && !said {
		return
	}
	date, used := utcDay(gw.now()), int64(0)
	if gw.usage != nil {
		date, used = gw.usage.record(total)
	}
	allowance := allowanceAfterCall(date, used, gateway, total)
	gw.mu.Lock()
	gw.allowance = &allowance
	gw.mu.Unlock()
}

func (gw *freeGateway) recordHealth(id, failure string) {
	if gw.health != nil {
		gw.health.record(id, failure)
	}
}

// failover takes in what a failed attempt teaches (the pace, the model's health, a gated model)
// and reports whether the next candidate may take over. Never after output began, never on the
// person's own cancellation, and never on the gateway's own limit or outage: every model sits
// behind that, so switching would only spend more of it.
func (gw *freeGateway) failover(ctx context.Context, failure *attemptFailure, id string, router, streamed bool) bool {
	status := failure.status
	gatewayOwned := failure.headers.Get(freeGatewayErrorHeader) != ""
	aborted := ctx.Err() != nil
	refused := (failure.refusal == "" || status == http.StatusBadGateway) &&
		(status == http.StatusForbidden || status == http.StatusNotFound || status == http.StatusTooManyRequests || status >= 500)
	// A per-minute 429 teaches the pacer, so the next request waits out the limiter instead of
	// racing it.
	if status == http.StatusTooManyRequests && !gatewayOwned {
		gw.pacer.reportRateLimited(retryAfterHeader(failure.headers, gw.now()))
	}
	// A model's own failure counts against it; a cancellation or a gateway limit does not.
	if !aborted && !gatewayOwned && (failure.silent || refused || failure.refusal != "") {
		reason := "invalid response"
		switch {
		case failure.silent:
			reason = "timeout"
		case status != 0:
			reason = fmt.Sprintf("HTTP %d", status)
		}
		gw.recordHealth(id, reason)
	}
	if router && !streamed && (status == http.StatusForbidden || status == http.StatusNotFound) {
		gw.mu.Lock()
		if gw.refused == nil {
			gw.refused = map[string]bool{}
		}
		gw.refused[id] = true
		gw.mu.Unlock()
	}
	return router && !streamed && !aborted && !gatewayOwned && (failure.silent || refused)
}

// retryAfterHeader is a retry-after header as a wait: seconds, or an HTTP date.
func retryAfterHeader(h http.Header, now time.Time) time.Duration {
	text := strings.TrimSpace(h.Get("retry-after"))
	if seconds, err := strconv.ParseFloat(text, 64); err == nil && seconds > 0 {
		return time.Duration(min(seconds, installMaxRetryAfter.Seconds()) * float64(time.Second))
	}
	if at, err := http.ParseTime(text); err == nil {
		return max(0, at.Sub(now))
	}
	return 0
}

// reported is the failure that ends a call, as the person reads it.
func (gw *freeGateway) reported(ctx context.Context, failure *attemptFailure) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case failure.refusal != "":
		return freeError(failure.refusal, failure.status, failure.retryable, 0, nil)
	case failure.silent:
		return freeError("The free model sent nothing in time. Retry, or choose a faster one with /model.", http.StatusGatewayTimeout, true, 0, failure.cause)
	case failure.transport:
		// Reported as the network failure it is, with the transport error as the cause, rather than
		// an invented "server error".
		return freeError("Could not reach the free gateway. Check connectivity and retry, or set your own OPENROUTER_API_KEY; no paid fallback was attempted.", 0, true, 0, failure.cause)
	}
	status := failure.status
	if status == 0 {
		status = http.StatusServiceUnavailable
	}
	// The gateway's own errors name the limit reached, when it resets and how to get more
	// capacity, so they are relayed rather than replaced.
	described := describeGatewayFailure(status, failure.headers.Get(freeGatewayErrorHeader) != "", failure.headers, failure.body, gw.now())
	pe := freeError(described.message, status, described.retryable, described.retryAfter, nil)
	pe.ErrorType = described.kind
	return pe
}
