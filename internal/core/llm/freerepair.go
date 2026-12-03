package llm

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Repairs for the tool-call arguments small free models get almost right (tool-call-repair.ts).
//
// A free model's arguments often arrive as JSON with a trailing comma, wrapped in a ```json fence,
// single-quoted, double-encoded, or with the final closing brace missing. Each of those has
// exactly one object the model meant, so repairing it costs nothing, where rejecting it costs a
// whole extra request of a rationed day. Anything ambiguous is left alone: the loop then tells the
// model what was wrong. Free mode only; a paid provider's malformed call is rare and worth seeing.

var fencedArguments = regexp.MustCompile("(?is)^```[a-z]*\\s*\\n?(.*?)\\n?\\s*```$")

func isJSONObject(text string) bool {
	var object map[string]any
	return json.Unmarshal([]byte(text), &object) == nil && object != nil
}

// repairToolArguments is the arguments object the model meant, as JSON, or the text unchanged
// when it cannot be repaired without guessing.
func repairToolArguments(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "{}"
	}
	if fenced := fencedArguments.FindStringSubmatch(text); fenced != nil {
		text = strings.TrimSpace(fenced[1])
	}
	if isJSONObject(text) {
		return text
	}
	// A JSON string that itself holds the object (double-encoded arguments).
	var inner string
	if json.Unmarshal([]byte(text), &inner) == nil && isJSONObject(inner) {
		return inner
	}
	// Single quotes to double only when the text has no double quotes at all: then there is no
	// mixing to misread.
	if !strings.Contains(text, `"`) && strings.Contains(text, "'") {
		text = strings.ReplaceAll(text, "'", `"`)
	}
	text = withoutTrailingCommas(text)
	if isJSONObject(text) {
		return text
	}
	if closed, ok := closeOpenBrackets(text); ok {
		if closed = withoutTrailingCommas(closed); isJSONObject(closed) {
			return closed
		}
	}
	return raw
}

// withoutTrailingCommas removes commas that directly precede `}` or `]`, outside strings.
func withoutTrailingCommas(text string) string {
	var out strings.Builder
	inString := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case inString:
			out.WriteByte(c)
			if c == '\\' && i+1 < len(text) {
				i++
				out.WriteByte(text[i])
			} else if c == '"' {
				inString = false
			}
			continue
		case c == '"':
			inString = true
		case c == ',':
			if rest := strings.TrimLeft(text[i+1:], " \t\r\n"); strings.HasPrefix(rest, "}") || strings.HasPrefix(rest, "]") {
				continue
			}
		}
		out.WriteByte(c)
	}
	return out.String()
}

// closeOpenBrackets closes up to two brackets left open at the end. An unterminated string is a
// truncated value, not a missing brace, and is not safe to complete.
func closeOpenBrackets(text string) (string, bool) {
	var stack []byte
	inString := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case inString:
			if c == '\\' {
				i++
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
		case c == '{':
			stack = append(stack, '}')
		case c == '[':
			stack = append(stack, ']')
		case c == '}' || c == ']':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				return "", false
			}
			stack = stack[:len(stack)-1]
		}
	}
	if inString || len(stack) == 0 || len(stack) > 2 {
		return "", false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		text += string(stack[i])
	}
	return text, true
}
