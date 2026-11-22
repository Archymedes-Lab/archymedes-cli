package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/chrisnkuno/friday-cli/internal/core/agents"
	"github.com/chrisnkuno/friday-cli/internal/core/loop"
)

type translator struct {
	root, model, failure, final string
	iteration, calls            int
	open                        map[string]string
	paths                       map[string][]string
	messages                    map[string]string
	order                       []string
	streamed                    map[string]bool
	todos                       []map[string]string
	totals                      loop.Usage
}

func newTranslator(root string) *translator { t := &translator{root: root}; t.begin(); return t }
func (t *translator) begin() {
	t.failure, t.final = "", ""
	t.iteration, t.calls = 0, 0
	t.open = map[string]string{}
	t.paths = map[string][]string{}
	t.messages = map[string]string{}
	t.order = nil
	t.streamed = map[string]bool{}
}
func notice(e loop.Event) agents.Notice { return agents.Notice{Kind: "runtime", Event: &e} }
func (t *translator) say(id, text string) agents.Notice {
	if _, ok := t.messages[id]; !ok {
		t.order = append(t.order, id)
	}
	t.messages[id] += text
	return notice(loop.Event{Type: loop.EventDelta, Iteration: t.iteration, Text: text})
}
func (t *translator) relative(file string) string {
	if !filepath.IsAbs(file) {
		return file
	}
	p, err := filepath.Rel(t.root, file)
	if err == nil && p != ".." && !strings.HasPrefix(p, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(p)
	}
	return file
}
func (t *translator) feed(method string, p map[string]any) []agents.Notice {
	switch method {
	case "item/agentMessage/delta":
		id, delta := str(p["itemId"]), str(p["delta"])
		if delta != "" {
			t.streamed[id] = true
			return []agents.Notice{t.say(id, delta)}
		}
	case "item/started":
		return t.started(record(p["item"]))
	case "item/completed":
		item := record(p["item"])
		id := str(item["id"])
		if item["type"] == "agentMessage" {
			text := str(item["text"])
			if item["phase"] == "final_answer" {
				t.final = text
			}
			if !t.streamed[id] && text != "" {
				t.streamed[id] = true
				return []agents.Notice{t.say(id, text)}
			}
			return nil
		}
		name, ok := t.open[id]
		if !ok {
			return nil
		}
		delete(t.open, id)
		content := "Done."
		failed := item["status"] == "failed" || item["status"] == "declined"
		switch item["type"] {
		case "commandExecution":
			content = fmt.Sprintf("exit %v\n%s", item["exitCode"], str(item["aggregatedOutput"]))
			if code, ok := item["exitCode"].(float64); ok && code != 0 {
				failed = true
			}
		case "fileChange":
			var parts []string
			for _, v := range list(item["changes"]) {
				c := record(v)
				parts = append(parts, "--- "+t.relative(str(c["path"]))+"\n"+str(c["diff"]))
			}
			content = strings.Join(parts, "\n")
		case "mcpToolCall":
			if e := str(record(item["error"])["message"]); e != "" {
				content = e
				failed = true
			} else {
				b, _ := json.Marshal(item["result"])
				content = string(b)
			}
		}
		if len(content) > 20_000 {
			content = strings.ToValidUTF8(content[:20_000], "") + "\n[truncated]"
		}
		return []agents.Notice{notice(loop.Event{Type: loop.EventToolResult, ToolCallID: id, ToolName: name, Effect: "none", Content: content, IsError: failed})}
	case "thread/tokenUsage/updated":
		last := record(record(p["tokenUsage"])["last"])
		count := func(k string) int { n, _ := last[k].(float64); return max(0, int(n)) }
		u := loop.Usage{InputTokens: count("inputTokens"), OutputTokens: count("outputTokens"), CachedInputTokens: count("cachedInputTokens"), ReasoningTokens: count("reasoningOutputTokens")}
		t.totals.Add(u)
		t.iteration++
		calls := t.calls
		t.calls = 0
		return []agents.Notice{notice(loop.Event{Type: loop.EventModelTurn, Iteration: t.iteration, Model: t.model, Usage: &u, ToolCallCount: calls})}
	case "turn/plan/updated":
		t.todos = nil
		for _, v := range list(p["plan"]) {
			step := record(v)
			status := "pending"
			switch step["status"] {
			case "inProgress":
				status = "in_progress"
			case "completed":
				status = "done"
			}
			t.todos = append(t.todos, map[string]string{"text": str(step["step"]), "status": status})
		}
	case "error":
		message := str(record(p["error"])["message"])
		if p["willRetry"] == true {
			return []agents.Notice{notice(loop.Event{Type: loop.EventRetry, Iteration: t.iteration, NextAttempt: 2, MaxAttempts: 2, Reason: "unknown"})}
		}
		t.failure = message
	case "thread/compacted":
		return []agents.Notice{{Kind: "compaction", Event: &loop.Event{Type: loop.EventCompaction}}}
	}
	return nil
}
func (t *translator) started(item map[string]any) []agents.Notice {
	id := str(item["id"])
	if id == "" || t.open[id] != "" {
		return nil
	}
	name, effect, args := "", "workspace", map[string]any{}
	switch item["type"] {
	case "commandExecution":
		name = "run_command"
		args["command"] = str(item["command"])
	case "fileChange":
		name = "edit_file"
		var paths []string
		for _, v := range list(item["changes"]) {
			paths = append(paths, t.relative(str(record(v)["path"])))
		}
		t.paths[id] = paths
		if len(paths) > 0 {
			args["path"] = paths[0]
			args["files"] = paths
		}
	case "mcpToolCall":
		name = str(item["server"]) + "." + str(item["tool"])
		effect = "external"
		args = record(item["arguments"])
	case "dynamicToolCall":
		name = str(item["tool"])
		effect = "external"
		args = record(item["arguments"])
	case "webSearch":
		name = "web_search"
		effect = "external"
		args["query"] = str(item["query"])
	default:
		return nil
	}
	t.open[id] = name
	t.calls++
	return []agents.Notice{notice(loop.Event{Type: loop.EventToolCall, ToolCallID: id, ToolName: name, Effect: effect, Arguments: args})}
}
func (t *translator) finish(status, reason string, cancelled bool) ([]agents.Notice, agents.OutsideTurn) {
	var notices []agents.Notice
	for id, name := range t.open {
		notices = append(notices, notice(loop.Event{Type: loop.EventToolResult, ToolCallID: id, ToolName: name, IsError: true, Effect: "none", Content: "Ended before it finished."}))
	}
	t.open = map[string]string{}
	var parts []string
	for _, id := range t.order {
		if strings.TrimSpace(t.messages[id]) != "" {
			parts = append(parts, t.messages[id])
		}
	}
	text := strings.Join(parts, "\n\n")
	r := loop.Result{Status: loop.Completed, Text: t.final}
	if r.Text == "" {
		r.Text = text
	}
	if r.Text == "" {
		r.Text = "Codex finished."
	}
	if cancelled || status == "interrupted" {
		r.Status, r.Text = loop.Cancelled, "Stopped."
	} else if status != "completed" {
		if reason == "" {
			reason = t.failure
		}
		if reason == "" {
			reason = "Codex stopped before finishing the turn."
		}
		r.Status, r.Text, r.Err = loop.Failed, reason, errors.New(reason)
	}
	notices = append(notices, notice(loop.Event{Type: loop.EventStop, Status: string(r.Status), Summary: r.Text}))
	return notices, agents.OutsideTurn{Reply: text, Result: r}
}
