// Package codextest runs a deterministic app-server in the Go test executable.
package codextest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const Env = "FRIDAY_FAKE_CODEX"

func Active() bool { return os.Getenv(Env) == "1" }
func Main() {
	if len(os.Args) > 1 && os.Args[1] == "login" {
		fmt.Println("Logged in using ChatGPT")
		return
	}
	scan := bufio.NewScanner(os.Stdin)
	write := func(v any) { b, _ := json.Marshal(v); fmt.Println(string(b)) }
	event := func(method string, p any) { write(map[string]any{"method": method, "params": p}) }
	log, _ := os.OpenFile(os.Getenv("FAKE_CODEX_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if log != nil {
		defer log.Close()
	}
	pending := ""
	turn := 0
	complete := func(status string) {
		event("turn/completed", map[string]any{"threadId": "codex-thread", "turn": map[string]any{"id": fmt.Sprint(turn), "status": status}})
	}
	for scan.Scan() {
		if log != nil {
			fmt.Fprintln(log, scan.Text())
		}
		var f struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
			Result map[string]any  `json:"result"`
		}
		_ = json.Unmarshal(scan.Bytes(), &f)
		reply := func(v any) { write(map[string]any{"id": f.ID, "result": v}) }
		switch f.Method {
		case "initialize":
			reply(map[string]any{"userAgent": "fake-codex"})
		case "account/read":
			reply(map[string]any{"account": map[string]any{"type": "chatgpt"}, "requiresOpenaiAuth": true})
		case "thread/start", "thread/resume":
			reply(map[string]any{"thread": map[string]any{"id": "codex-thread"}, "model": "fake-model"})
		case "model/list":
			reply(map[string]any{"data": []any{map[string]any{"id": "fake-model", "model": "fake-model"}}})
		case "turn/start":
			turn++
			reply(map[string]any{"turn": map[string]any{"id": fmt.Sprint(turn)}})
			b, _ := json.Marshal(f.Params["input"])
			text := string(b)
			if strings.Contains(text, "wait") {
				pending = "wait"
				continue
			}
			if strings.Contains(text, "crash") {
				return
			}
			if strings.Contains(text, "fail") {
				complete("failed")
				continue
			}
			if strings.Contains(text, "approve") {
				pending = "approval"
				event("item/started", map[string]any{"threadId": "codex-thread", "item": map[string]any{"id": "cmd", "type": "commandExecution", "command": "touch result.txt"}})
				write(map[string]any{"id": "approval-1", "method": "item/commandExecution/requestApproval", "params": map[string]any{"threadId": "codex-thread", "itemId": "cmd", "command": "touch result.txt"}})
				continue
			}
			event("item/agentMessage/delta", map[string]any{"threadId": "codex-thread", "itemId": "msg", "delta": "Codex reply."})
			event("item/completed", map[string]any{"threadId": "codex-thread", "item": map[string]any{"id": "msg", "type": "agentMessage", "text": "Codex reply.", "phase": "final_answer"}})
			complete("completed")
		case "turn/interrupt":
			reply(map[string]any{})
			complete("interrupted")
			pending = ""
		case "turn/steer":
			reply(map[string]any{})
			complete("completed")
			pending = ""
		case "":
			if string(f.ID) == `"approval-1"` && pending == "approval" {
				event("item/completed", map[string]any{"threadId": "codex-thread", "item": map[string]any{"id": "cmd", "type": "commandExecution", "status": "completed", "exitCode": 0, "aggregatedOutput": "ok"}})
				event("item/agentMessage/delta", map[string]any{"threadId": "codex-thread", "itemId": "msg", "delta": "Approved reply."})
				complete("completed")
				pending = ""
			}
		}
	}
}
