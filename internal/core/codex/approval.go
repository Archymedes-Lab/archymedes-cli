package codex

import (
	"context"
	"fmt"
	"strings"

	"github.com/chrisnkuno/friday-cli/internal/core/policy"
	"github.com/chrisnkuno/friday-cli/internal/core/tool"
)

func (s *Session) answer(ctx context.Context, method string, p map[string]any) (any, error) {
	switch method {
	case "item/tool/requestUserInput":
		answers := map[string]any{}
		for _, v := range list(p["questions"]) {
			q := record(v)
			var labels []string
			for _, o := range list(q["options"]) {
				labels = append(labels, str(record(o)["label"]))
			}
			values := []string{}
			if s.opts.Ask != nil {
				answer, err := s.opts.Ask(ctx, str(q["question"]), labels, false)
				if err == nil && answer != "" {
					values = append(values, answer)
				}
			}
			answers[str(q["id"])] = map[string]any{"answers": values}
		}
		return map[string]any{"answers": answers}, nil
	case "mcpServer/elicitation/request":
		return map[string]any{"action": "decline", "content": nil}, nil
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "execCommandApproval", "applyPatchApproval":
		name, args := "run_command", map[string]any{"command": p["command"]}
		if method == "execCommandApproval" {
			var argv []string
			for _, v := range list(p["command"]) {
				argv = append(argv, str(v))
			}
			args["command"] = strings.Join(argv, " ")
		}
		id := str(p["itemId"])
		if id == "" {
			id = str(p["callId"])
		}
		if method == "item/fileChange/requestApproval" || method == "applyPatchApproval" {
			name = "edit_file"
			s.mu.Lock()
			paths := append([]string(nil), s.tr.paths[id]...)
			s.mu.Unlock()
			if method == "applyPatchApproval" {
				for file := range record(p["fileChanges"]) {
					paths = append(paths, file)
				}
			}
			target := "files in the project"
			if len(paths) > 0 {
				target = strings.Join(paths, ", ")
			}
			args = map[string]any{"path": target}
		}
		s.mu.Lock()
		refused, mode := s.refused[name], s.mode
		s.mu.Unlock()
		decision := policy.Deny
		if !refused && mode != policy.Plan && s.opts.Approve != nil {
			shown := &tool.Tool{Name: name, Effect: tool.EffectWorkspace}
			call := tool.Call{ID: id, Name: name, Args: args}
			summary := policy.DescribeToolCall(call, shown)
			if reason := str(p["reason"]); reason != "" {
				summary += " — " + reason
			}
			d, err := s.opts.Approve(ctx, policy.Request{Call: call, Tool: shown, Summary: summary})
			if err == nil {
				decision = d
			}
		}
		if decision == policy.DenyAlways {
			s.mu.Lock()
			s.refused[name] = true
			s.mu.Unlock()
		}
		answer := "decline"
		switch decision {
		case policy.Allow:
			answer = "accept"
		case policy.AllowAlways, policy.AllowPattern:
			answer = "acceptForSession"
		}
		if method == "execCommandApproval" || method == "applyPatchApproval" {
			switch answer {
			case "accept":
				answer = "approved"
			case "acceptForSession":
				answer = "approved_for_session"
			default:
				return map[string]any{"decision": map[string]any{"denied": map[string]any{"rejection": "The person refused this."}}}, nil
			}
		}
		return map[string]any{"decision": answer}, nil
	}
	return nil, fmt.Errorf("Friday does not answer Codex request %s", method)
}
