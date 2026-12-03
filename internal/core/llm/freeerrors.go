package llm

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// What a failed request through a free gateway means, in one line that says what to do next
// (free-errors.ts). The gateway's 429 body names which limit was reached with `kind`; only the
// gateway's own messages (marked x-free-gateway-error and cleaned server-side) are shown, and
// upstream text never is, because it can carry anything, the request included.

const (
	freeGatewayErrorHeader = "x-free-gateway-error"
	// freeRetryAfterCeiling: a longer retry-after than this is the daily reset, not the per-minute limit.
	freeRetryAfterCeiling = 120
	freeAddKey            = "add your own free OpenRouter key (friday settings → OpenRouter API key) to keep going"
)

// freeLimitBody is the gateway's error body, `{error: {message, code, type, kind, reset_utc,
// retry_after_seconds, retryable}}`, each field checked on its own.
type freeLimitBody struct {
	message  string
	kind     string // daily_tokens, daily_requests or per_minute
	resetUTC string
	// retryAfterSeconds is negative when the body named none.
	retryAfterSeconds float64
	// code, errType and retryable are what an in-stream error event says of itself.
	code      int
	errType   string
	retryable bool
}

// parseFreeLimitBody reads an error body, or the error object itself. Absent or malformed is empty.
func parseFreeLimitBody(data []byte) freeLimitBody {
	out := freeLimitBody{retryAfterSeconds: -1}
	var raw map[string]any
	if json.Unmarshal(data, &raw) != nil {
		return out
	}
	if inner, ok := raw["error"].(map[string]any); ok {
		raw = inner
	}
	if message, ok := raw["message"].(string); ok {
		out.message = clip(strings.TrimSpace(controlChars.ReplaceAllString(message, " ")), 300)
	}
	switch kind, _ := raw["kind"].(string); kind {
	case "daily_tokens", "daily_requests", "per_minute":
		out.kind = kind
	}
	if reset, ok := raw["reset_utc"].(string); ok {
		if at, ok := isoTime(reset); ok {
			out.resetUTC = isoText(at)
		}
	}
	if seconds, ok := raw["retry_after_seconds"].(float64); ok && seconds >= 0 && !math.IsInf(seconds, 0) {
		out.retryAfterSeconds = seconds
	}
	switch code := raw["code"].(type) {
	case float64:
		out.code = int(code)
	case string:
		out.code, _ = strconv.Atoi(code)
	}
	out.errType, _ = raw["type"].(string)
	out.retryable, _ = raw["retryable"].(bool)
	return out
}

var saysReset = regexp.MustCompile(`(?i)\bresets?\b`)

// withFreeResetTime adds the reset time to a gateway 429 message that does not already say it:
// the gateway names the reset in its daily messages but not in its per-minute ones, and
// x-free-reset-utc is on every 429.
func withFreeResetTime(message, resetsAt string, now time.Time) string {
	reset := resetClock(resetsAt)
	if reset == "" || saysReset.MatchString(message) {
		return message
	}
	at, _ := isoTime(resetsAt)
	inWords := ""
	if wait := at.Sub(now); wait > 0 {
		minutes := int(math.Ceil(wait.Minutes()))
		if hours := minutes / 60; hours > 0 {
			inWords = fmt.Sprintf(" (in %dh %dm)", hours, minutes%60)
		} else {
			inWords = fmt.Sprintf(" (in %dm)", minutes)
		}
	}
	trimmed := strings.TrimRight(message, " \t\r\n")
	if !strings.HasSuffix(trimmed, ".") && !strings.HasSuffix(trimmed, "!") && !strings.HasSuffix(trimmed, "?") {
		trimmed += "."
	}
	return fmt.Sprintf("%s Allowance resets at %s%s.", trimmed, reset, inWords)
}

// freeFailure is a failure as the person reads it, whether asking again can help, and when.
type freeFailure struct {
	message    string
	retryable  bool
	retryAfter time.Duration
	// kind names the limit a 429 reached, when the gateway said.
	kind string
}

// describeGatewayFailure is the one-line description, retryability and wait of an HTTP failure
// through a gateway. A 429 for the day's allowance is not retried (no wait within today gets past
// it); a per-minute one is.
func describeGatewayFailure(status int, gatewayOwned bool, headers http.Header, body freeLimitBody, now time.Time) freeFailure {
	relayed := ""
	if gatewayOwned {
		relayed = body.message
	}
	retryAfterSeconds := body.retryAfterSeconds
	if retryAfterSeconds < 0 {
		if seconds, err := strconv.ParseFloat(strings.TrimSpace(headers.Get("retry-after")), 64); err == nil && seconds > 0 && !math.IsInf(seconds, 0) {
			retryAfterSeconds = seconds
		}
	}
	out := freeFailure{retryable: status == http.StatusTooManyRequests || status >= 500, kind: body.kind}
	if retryAfterSeconds > 0 {
		out.retryAfter = time.Duration(min(retryAfterSeconds, installMaxRetryAfter.Seconds()) * float64(time.Second))
	}
	allowance, _ := parseFreeAllowance(headers)
	switch {
	case status == http.StatusTooManyRequests:
		// The body's kind is authoritative; without it, a spent count or a long wait means the day.
		daily := body.kind != "per_minute"
		if body.kind == "" {
			daily = (allowance.remainingTokens != nil && *allowance.remainingTokens == 0) ||
				(allowance.remainingRequests != nil && *allowance.remainingRequests == 0) || retryAfterSeconds > freeRetryAfterCeiling
		}
		canned := "Free gateway limit reached. Wait before retrying, or set your own OPENROUTER_API_KEY."
		switch body.kind {
		case "daily_tokens":
			canned = "Today's free token allowance is used up; " + freeAddKey + "."
		case "daily_requests":
			canned = "Today's free request allowance is used up; " + freeAddKey + "."
		case "per_minute":
			canned = "The free gateway is busy (per-minute limit). Wait a moment and retry."
		}
		out.message = withFreeResetTime(firstNonEmpty(relayed, canned), firstNonEmpty(body.resetUTC, allowance.resetsAt), now)
		out.retryable = !daily
	case status == http.StatusRequestEntityTooLarge:
		out.message = "The conversation is too large for the free gateway. Start a new session."
	case status == http.StatusForbidden:
		out.message = "This free model refused the request. Choose another with /model."
	default:
		out.message = firstNonEmpty(relayed, "The free gateway could not complete the request. Try again later, or set your own OPENROUTER_API_KEY; no paid fallback was attempted.")
	}
	return out
}
