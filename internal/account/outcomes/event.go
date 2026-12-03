package outcomes

import (
	"crypto/rand"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/chrisnkuno/friday-cli/internal/account/jsjson"
)

// Receipt is what a routing receipt contributes to an event: three numbers and nothing else.
type Receipt struct {
	Retries               float64
	PredictedOutcomeScore *float64
	OutcomeScore          *float64
}

// TaskInput is what a task end may report. Only these fields exist, and each is normalised to an
// enum, a bucket or a bounded count before it reaches an event: there is no slot a prompt, an
// answer, a path, a repository or file name, or an error message could travel in.
type TaskInput struct {
	Engine   string
	Provider string // "" is absent
	Model    string // "" is absent; anything not a public model id is reported as "custom"
	Effort   string
	Status   string

	ToolCalls  float64
	Iterations float64
	// Repairs, ElapsedMs and ActualModelRwf are absent when nil.
	Repairs         *float64
	ElapsedMs       *float64
	ActualModelRwf  *float64
	RoutingReceipts []Receipt
}

// FeatureKeys is every key an event's features can carry, in wire order.
var FeatureKeys = []string{"engine", "route", "provider", "model", "effort", "tool_calls", "repairs", "turns", "duration_bucket", "cost_bucket_rwf", "reliability_bucket", "exit_status"}

var (
	engines   = []string{"archymedes", "claude", "codex", "terminal", "other"}
	efforts   = []string{"auto", "minimal", "low", "medium", "high", "xhigh", "max"}
	statuses  = []string{"completed", "failed", "blocked", "needs_approval", "needs_verification", "cancelled", "iteration_limit", "other"}
	providers = []string{"anthropic", "openai", "archymedes-cloud", "openrouter", "google", "xai", "deepseek", "mistral", "groq", "ollama", "openai-compatible", "free", "claude", "codex"}
)

// jsSpace is JavaScript's whitespace (what String.prototype.trim removes and \s matches).
var jsSpace = "\t\n\v\f\r " + string([]rune{0xa0, 0x1680, 0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007, 0x2008, 0x2009, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff})

func jsTrim(s string) string { return strings.Trim(s, jsSpace) }

// jsLower is toLowerCase for the one letter Go lowers differently (İ keeps its dot in JavaScript).
func jsLower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, string(rune(0x130)), "i"+string(rune(0x307))))
}

func oneOf(value string, allowed []string, fallback string) string {
	normal := jsLower(jsTrim(value))
	for _, a := range allowed {
		if a == normal {
			return normal
		}
	}
	return fallback
}

// count is a non-negative whole count, capped so an outlier cannot fingerprint a session.
func count(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0
	}
	return math.Min(10_000, math.Floor(value))
}

var (
	modelExtension = regexp.MustCompile(`(?i)\.(gguf|bin|safetensors|pt|pth|onnx|ts|tsx|js|py|go|rs|json|ya?ml|md|txt|env)$`)
	modelUUID      = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	notAlphabet    = regexp.MustCompile(`[^a-z0-9_.:-]+`)
	dashes         = regexp.MustCompile(`-{2,}`)
	digits7        = regexp.MustCompile(`^\d{7,}$`)
	hex16          = regexp.MustCompile(`^[0-9a-f]{16,}$`)
	fusedVersion   = regexp.MustCompile(`[0-9.]+[a-z]?$`)
	oSeries        = regexp.MustCompile(`^o[0-9]`)
	modelNumber    = regexp.MustCompile(`^(?:v?\d+(?:\.\d+)*[a-z]?|\d+x\d+b|\d+(?:\.\d+)?[bkm]|v\d+|r\d+|o\d+)$`)
)

func set(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

var (
	// Vendor namespaces that prefix a public model id (`openai/gpt-4o`, `models/gemini-2.5-pro`).
	modelNamespaces = set("models", "openai", "anthropic", "google", "meta-llama", "meta", "mistralai", "x-ai", "deepseek", "qwen",
		"openrouter", "cohere", "nvidia", "microsoft", "amazon", "moonshotai", "z-ai", "perplexity")
	// Public model families an id must start with. A name that starts anywhere else is a person's own.
	modelFamilies = set("claude", "gpt", "gemini", "gemma", "grok", "deepseek", "mistral", "mixtral", "codestral", "ministral", "pixtral",
		"llama", "qwen", "qwq", "phi", "command", "kimi", "glm", "nova", "sonar", "friday", "auto", "chatgpt", "codex", "o")
	// Words that only ever describe a variant of a public model. Anything else could be a name.
	modelWords = set("mini", "nano", "micro", "turbo", "pro", "flash", "lite", "sonnet", "opus", "haiku", "fable", "instruct", "chat",
		"latest", "preview", "thinking", "coder", "code", "large", "medium", "small", "versatile", "terra", "free", "auto",
		"reasoner", "reasoning", "max", "ultra", "plus", "base", "vision", "exp", "experimental", "online", "beta", "nemo",
		"codex", "image", "audio", "realtime", "search", "deep", "research", "it", "moe", "thinking", "high", "low",
		"r", "v", "instant", "router", "scout", "maverick", "distill", "distilled", "tiny", "oss", "next", "hermes")
)

const separators = "-_.:"

// identifierSegment is a date stamp or digit run (7+ digits), or a hash-like hex token.
func identifierSegment(segment string) bool {
	return digits7.MatchString(segment) || (hex16.MatchString(segment) && strings.ContainsAny(segment, "0123456789") && strings.ContainsAny(segment, "abcdef"))
}

// NormaliseModelID is a model id in the feature alphabet, or "custom". Model ids are the one
// feature a person can type freely, so anything shaped like a path or a sentence, and anything
// that is not a public model's name, is never sent.
func NormaliseModelID(raw string) string {
	value := jsTrim(raw)
	if value == "" || len(utf16.Encode([]rune(value))) > 96 {
		return "custom"
	}
	if strings.ContainsAny(value, jsSpace+`\`) || strings.ContainsAny(value[:1], "/~.") || strings.Count(value, "/") > 1 {
		return "custom"
	}
	if modelExtension.MatchString(value) || modelUUID.MatchString(value) {
		return "custom"
	}
	normal := notAlphabet.ReplaceAllString(strings.ReplaceAll(jsLower(value), "/", ":"), "-")
	// Snapshot dates (`-20250929`) and fine-tune hashes are identifiers, not the model: drop the
	// segment so the family still reports.
	var kept strings.Builder
	start := 0
	flush := func(end int) {
		segment := normal[start:end]
		bare := segment
		if bare != "" && strings.IndexByte(separators, bare[0]) >= 0 {
			bare = bare[1:]
		}
		if !identifierSegment(bare) {
			kept.WriteString(segment)
		}
		start = end
	}
	for i := 1; i < len(normal); i++ {
		if strings.IndexByte(separators, normal[i]) >= 0 {
			flush(i)
		}
	}
	flush(len(normal))
	normal = strings.Trim(dashes.ReplaceAllString(kept.String(), "-"), separators)
	if len(normal) > 64 {
		normal = normal[:64]
	}
	if IsEnum(normal) && IsPublicModelID(normal) {
		return normal
	}
	return "custom"
}

// IsPublicModelID is whether a normalised id is a public model and nothing else: an optional vendor
// namespace, a known family, then only version numbers, sizes and variant words. It is an
// allow-list, because a customer's name cannot be recognised by its shape.
func IsPublicModelID(normal string) bool {
	rest := normal
	if colon := strings.Index(normal, ":"); colon > 0 && modelNamespaces[normal[:colon]] {
		rest = normal[colon+1:]
	}
	pieces := strings.FieldsFunc(rest, func(r rune) bool { return r == '-' || r == '_' || r == ':' })
	if len(pieces) == 0 {
		return false
	}
	head := pieces[0]
	family := head
	if loc := fusedVersion.FindStringIndex(head); loc != nil {
		family = head[:loc[0]]
	}
	if family == "" {
		family = head
	}
	if !modelFamilies[family] && !oSeries.MatchString(head) {
		return false
	}
	for _, piece := range pieces[1:] {
		if !modelNumber.MatchString(piece) && !modelWords[piece] {
			return false
		}
	}
	return true
}

// VersionToken is the app version as the protocol's version token, or "unknown" (never free text).
func VersionToken(raw string) string {
	if appVersion.MatchString(raw) {
		return raw
	}
	return "unknown"
}

func positive(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return v
}

// DurationBucket is how long a task took, as one of five buckets.
func DurationBucket(elapsedMs float64) string {
	switch ms := positive(elapsedMs); {
	case ms < 10_000:
		return "lt_10s"
	case ms < 60_000:
		return "lt_1m"
	case ms < 300_000:
		return "lt_5m"
	case ms < 1_800_000:
		return "lt_30m"
	}
	return "gte_30m"
}

// CostBucket is spend in Rwandan francs, bucketed by order of magnitude.
func CostBucket(rwf float64) string {
	switch value := positive(rwf); {
	case value == 0:
		return "0"
	case value < 10:
		return "lt_10"
	case value < 100:
		return "lt_100"
	case value < 1_000:
		return "lt_1k"
	case value < 10_000:
		return "lt_10k"
	}
	return "gte_10k"
}

func unitScore(value *float64) (float64, bool) {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return 0, false
	}
	return math.Max(0, math.Min(1, *value)), true
}

// TaskFeatures are the task's features: enums, buckets and counts only.
func TaskFeatures(input TaskInput) *jsjson.Object {
	receipts := input.RoutingReceipts
	features := jsjson.NewObject("engine", oneOf(input.Engine, engines, "other"))
	if len(receipts) > 0 {
		features.Set("route", "exchange")
	} else {
		features.Set("route", "direct")
	}
	if input.Provider != "" {
		features.Set("provider", oneOf(input.Provider, providers, "custom"))
	}
	if input.Model != "" {
		features.Set("model", NormaliseModelID(input.Model))
	}
	if effort := oneOf(input.Effort, efforts, ""); effort != "" {
		features.Set("effort", effort)
	}
	features.Set("tool_calls", count(input.ToolCalls))
	if input.Repairs != nil {
		features.Set("repairs", count(*input.Repairs))
	} else {
		var retries float64
		for _, receipt := range receipts {
			retries += count(receipt.Retries)
		}
		features.Set("repairs", math.Min(10_000, retries))
	}
	features.Set("turns", count(input.Iterations))
	if input.ElapsedMs != nil {
		features.Set("duration_bucket", DurationBucket(*input.ElapsedMs))
	}
	if input.ActualModelRwf != nil {
		features.Set("cost_bucket_rwf", CostBucket(*input.ActualModelRwf))
	}
	if len(receipts) > 0 {
		if reliability, ok := unitScore(receipts[len(receipts)-1].OutcomeScore); ok {
			features.Set("reliability_bucket", math.Floor(reliability*10)/10)
		}
	}
	features.Set("exit_status", oneOf(input.Status, statuses, "other"))
	return features
}

// Context is what an event carries besides the task: the install, the consent and the moment.
type Context struct {
	InstallID  string
	GrantedAt  string
	AppVersion string
	Now        time.Time
	// ID is the event's id; a new UUID when empty.
	ID string
}

// ISOTime is a moment as JavaScript's toISOString writes it.
func ISOTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// Build makes the event a finished task becomes.
func Build(input TaskInput, context Context) Event {
	features := TaskFeatures(input)
	status, _ := features.String("exit_status")
	id := context.ID
	if id == "" {
		id = NewUUID()
	}
	event := jsjson.NewObject(
		"schema", Schema,
		"id", id,
		"product", productForFriday,
		"kind", "task",
		"occurredAt", ISOTime(context.Now),
		"installId", context.InstallID,
		"appVersion", VersionToken(context.AppVersion),
		"consent", jsjson.NewObject("scope", "outcomes", "grantedAt", context.GrantedAt),
		"features", features,
	)
	if n := len(input.RoutingReceipts); n > 0 {
		if predicted, ok := unitScore(input.RoutingReceipts[n-1].PredictedOutcomeScore); ok {
			event.Set("prediction", jsjson.NewObject("label", "completed", "p", predicted))
		}
	}
	value := 0.0
	if status == "completed" {
		value = 1
	}
	event.Set("outcome", jsjson.NewObject("label", status, "value", value))
	return Event{object: event}
}

// NewUUID is a random UUID v4, lower case.
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
