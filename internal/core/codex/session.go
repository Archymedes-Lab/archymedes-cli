package codex

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/chrisnkuno/friday-cli/internal/core/agents"
	"github.com/chrisnkuno/friday-cli/internal/core/loop"
	"github.com/chrisnkuno/friday-cli/internal/core/policy"
)

type Options struct {
	Root, Executable       string
	Environ                []string
	Mode                   policy.Mode
	Model, Resume, Preface string
	Transcript             func() string
	Effort                 func() string
	Notify                 func(agents.Notice)
	Approve                policy.Prompt
	Ask                    agents.Asker
}

// Session keeps one app-server and thread warm across turns.
type Session struct {
	opts                   Options
	startMu                sync.Mutex
	mu                     sync.Mutex
	emitMu                 sync.Mutex
	proc                   *rpc
	thread, model, preface string
	mode                   policy.Mode
	closed                 bool
	turn                   *turn
	tr                     *translator
	refused                map[string]bool
}
type turn struct {
	ctx       context.Context
	id        string
	done      chan agents.OutsideTurn
	steers    []string
	cancelled bool
}

func Open(ctx context.Context, opts Options) (*Session, error) {
	if opts.Executable == "" {
		return nil, fmt.Errorf("Codex is not installed: %s", InstallURL)
	}
	if opts.Notify == nil {
		opts.Notify = func(agents.Notice) {}
	}
	s := &Session{opts: opts, thread: opts.Resume, model: opts.Model, preface: opts.Preface, mode: opts.Mode, tr: newTranslator(opts.Root), refused: map[string]bool{}}
	if _, err := s.ensure(ctx); err != nil {
		s.Close()
		return nil, fmt.Errorf("Codex did not start: %w", err)
	}
	return s, nil
}

func Policy(mode policy.Mode, root string) (string, string, map[string]any) {
	if mode == policy.Plan {
		return "never", "read-only", map[string]any{"type": "readOnly", "networkAccess": false}
	}
	approval := "untrusted"
	if mode == policy.Auto {
		approval = "on-request"
	}
	return approval, "workspace-write", map[string]any{"type": "workspaceWrite", "writableRoots": []string{root}, "networkAccess": false, "excludeTmpdirEnvVar": false, "excludeSlashTmp": false}
}

func (s *Session) ensure(ctx context.Context) (*rpc, error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.mu.Lock()
	p, closed, resume, model, mode := s.proc, s.closed, s.thread, s.model, s.mode
	s.mu.Unlock()
	if closed {
		return nil, errors.New("this session is closed")
	}
	if p != nil {
		return p, nil
	}
	p, err := startRPC(s.opts.Executable, s.opts.Root, s.opts.Environ)
	if err != nil {
		return nil, err
	}
	go s.pump(p)
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	fail := func(err error) (*rpc, error) { p.close(); return nil, err }
	if err = p.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": "archymedes", "title": "Friday", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}}, nil); err != nil {
		return fail(err)
	}
	if err = p.write(map[string]any{"method": "initialized"}); err != nil {
		return fail(err)
	}
	var account struct {
		Account  *struct{} `json:"account"`
		Requires bool      `json:"requiresOpenaiAuth"`
	}
	if err = p.call(ctx, "account/read", map[string]any{"refreshToken": false}, &account); err != nil {
		return fail(err)
	}
	if account.Requires && account.Account == nil {
		return fail(errors.New("sign in to Codex in Providers (alt+p), or run `codex login`"))
	}
	approval, sandbox, _ := Policy(mode, s.opts.Root)
	params := map[string]any{"cwd": s.opts.Root, "approvalPolicy": approval, "sandbox": sandbox}
	if model != "" && model != "default" {
		params["model"] = model
	}
	var result struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		Model string `json:"model"`
	}
	if resume != "" {
		params["threadId"], params["excludeTurns"] = resume, true
		err = p.call(ctx, "thread/resume", params, &result)
		if err != nil && ctx.Err() == nil {
			delete(params, "threadId")
			delete(params, "excludeTurns")
			s.mu.Lock()
			if s.opts.Transcript != nil {
				s.preface = s.opts.Transcript()
			}
			s.mu.Unlock()
			err = p.call(ctx, "thread/start", params, &result)
		}
	} else {
		err = p.call(ctx, "thread/start", params, &result)
	}
	if err != nil {
		return fail(err)
	}
	if result.Thread.ID == "" {
		return fail(errors.New("Codex returned no thread id"))
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fail(errors.New("this session is closed"))
	}
	select {
	case <-p.done:
		s.mu.Unlock()
		return fail(errors.New("Codex app-server exited"))
	default:
	}
	s.proc, s.thread = p, result.Thread.ID
	s.tr.model = result.Model
	s.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var models struct {
			Data []struct {
				ID     string `json:"id"`
				Model  string `json:"model"`
				Hidden bool   `json:"hidden"`
			} `json:"data"`
		}
		if p.call(ctx, "model/list", map[string]any{}, &models) == nil {
			var ids []string
			for _, m := range models.Data {
				if !m.Hidden {
					id := m.Model
					if id == "" {
						id = m.ID
					}
					if id != "" {
						ids = append(ids, id)
					}
				}
			}
			learn(ids)
		}
	}()
	return p, nil
}

func (s *Session) pump(p *rpc) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for f := range p.messages {
		if len(f.ID) > 0 {
			go func(f frame) {
				s.mu.Lock()
				requestCtx := ctx
				if s.turn != nil {
					requestCtx = s.turn.ctx
				}
				s.mu.Unlock()
				answer, err := s.answer(requestCtx, f.Method, object(f.Params))
				response := map[string]any{"id": f.ID, "result": answer}
				if err != nil {
					delete(response, "result")
					response["error"] = &rpcError{Code: -32601, Message: err.Error()}
				}
				_ = p.write(response)
			}(f)
			continue
		}
		s.emitMu.Lock()
		s.mu.Lock()
		params := object(f.Params)
		if id := str(params["threadId"]); id != "" && s.thread != "" && id != s.thread {
			s.mu.Unlock()
			s.emitMu.Unlock()
			continue
		}
		if s.turn != nil && (s.proc == p || s.proc == nil) {
			if f.Method == "turn/completed" {
				t := record(params["turn"])
				s.finishLocked(str(t["status"]), str(record(t["error"])["message"]))
			} else {
				notices := s.tr.feed(f.Method, params)
				s.mu.Unlock()
				for _, n := range notices {
					s.opts.Notify(n)
				}
				s.emitMu.Unlock()
				continue
			}
		}
		s.mu.Unlock()
		s.emitMu.Unlock()
	}
	s.emitMu.Lock()
	s.mu.Lock()
	if s.proc == p {
		s.proc = nil
		s.finishLocked("failed", "Codex app-server exited before finishing the turn.")
	}
	s.mu.Unlock()
	s.emitMu.Unlock()
}

// finishLocked is called with both locks; release mu while publishing to the interface.
func (s *Session) finishLocked(status, reason string) {
	t := s.turn
	if t == nil {
		return
	}
	s.turn = nil
	notices, result := s.tr.finish(status, reason, t.cancelled)
	if result.Result.Status != loop.Failed || result.Reply != "" {
		s.preface = ""
	}
	result.Steers = append([]string(nil), t.steers...)
	s.mu.Unlock()
	for _, n := range notices {
		s.opts.Notify(n)
	}
	t.done <- result
	s.mu.Lock()
}
func (s *Session) finish(status, reason string) {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finishLocked(status, reason)
}

func (s *Session) Turn(ctx context.Context, prompt string, files ...fantasy.FilePart) agents.OutsideTurn {
	p, err := s.ensure(ctx)
	if err != nil {
		return agents.OutsideTurn{Result: loop.Result{Status: loop.Failed, Err: err, Text: err.Error()}}
	}
	s.mu.Lock()
	if s.turn != nil {
		s.mu.Unlock()
		return agents.OutsideTurn{Result: loop.Result{Status: loop.Failed, Err: errors.New("a turn is already running")}}
	}
	t := &turn{ctx: ctx, done: make(chan agents.OutsideTurn, 1)}
	s.turn = t
	s.tr.begin()
	text := prompt
	if s.preface != "" {
		text = s.preface + "\n\n" + text
	}
	approval, _, sandbox := Policy(s.mode, s.opts.Root)
	input := []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}}
	for _, file := range files {
		input = append(input, map[string]any{"type": "image", "url": "data:" + file.MediaType + ";base64," + base64.StdEncoding.EncodeToString(file.Data)})
	}
	params := map[string]any{"threadId": s.thread, "input": input, "approvalPolicy": approval, "sandboxPolicy": sandbox}
	if s.model != "" && s.model != "default" {
		params["model"] = s.model
	}
	if s.opts.Effort != nil {
		switch effort := s.opts.Effort(); effort {
		case "minimal", "low", "medium", "high", "xhigh":
			params["effort"] = effort
		}
	}
	s.mu.Unlock()
	var result struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err = p.call(ctx, "turn/start", params, &result); err != nil {
		if ctx.Err() == nil {
			s.finish("failed", "Codex did not start the turn: "+err.Error())
			return <-t.done
		}
	} else {
		s.mu.Lock()
		t.id = result.Turn.ID
		s.mu.Unlock()
	}
	select {
	case out := <-t.done:
		return out
	case <-ctx.Done():
	}
	s.mu.Lock()
	t.cancelled = true
	id, thread := t.id, s.thread
	s.mu.Unlock()
	stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if id != "" {
		_ = p.call(stop, "turn/interrupt", map[string]any{"threadId": thread, "turnId": id}, nil)
	}
	cancel()
	select {
	case out := <-t.done:
		return out
	case <-time.After(5 * time.Second):
		// No acknowledged turn id or unresponsive interrupt: retire the process before accepting more work.
		s.mu.Lock()
		if s.proc == p {
			s.proc = nil
		}
		s.mu.Unlock()
		p.close()
		s.finish("interrupted", "")
		return <-t.done
	}
}

func (s *Session) Steer(text string) bool {
	s.mu.Lock()
	t, p, thread := s.turn, s.proc, s.thread
	if t == nil || t.id == "" || t.cancelled || p == nil {
		s.mu.Unlock()
		return false
	}
	id := t.id
	t.steers = append(t.steers, text)
	position := len(t.steers) - 1
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if p.call(ctx, "turn/steer", map[string]any{"threadId": thread, "expectedTurnId": id, "input": []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}}}, nil) != nil {
		s.mu.Lock()
		if position < len(t.steers) {
			t.steers = append(t.steers[:position], t.steers[position+1:]...)
		}
		s.mu.Unlock()
		return false
	}
	return true
}
func (s *Session) SetMode(_ context.Context, mode policy.Mode) error {
	s.mu.Lock()
	s.mode = mode
	s.mu.Unlock()
	return nil
}
func (s *Session) SetModel(_ context.Context, model string) error {
	s.mu.Lock()
	s.model = model
	s.mu.Unlock()
	return nil
}
func (s *Session) Model() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.model != "" && s.model != "default" {
		return s.model
	}
	if s.tr.model != "" {
		return s.tr.model
	}
	return "default"
}
func (s *Session) Thread() string { s.mu.Lock(); defer s.mu.Unlock(); return s.thread }
func (s *Session) Close() {
	s.mu.Lock()
	s.closed = true
	p := s.proc
	s.proc = nil
	if s.turn != nil {
		s.turn.cancelled = true
	}
	s.mu.Unlock()
	if p != nil {
		p.close()
	}
	s.finish("interrupted", "")
}
func (s *Session) Command(command, argument string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch command {
	case "tools":
		return map[string]any{"kind": "text", "text": "Codex runs its own tools and MCP servers inside its sandbox."}
	case "cost":
		return map[string]any{"kind": "text", "text": fmt.Sprintf("Codex on your plan: %d input tokens (%d cached), %d output tokens.", s.tr.totals.InputTokens, s.tr.totals.CachedInputTokens, s.tr.totals.OutputTokens)}
	case "todos":
		return map[string]any{"kind": "todos", "items": s.tr.todos}
	}
	return map[string]any{"kind": "error", "text": fmt.Sprintf("/%s is not available while Codex runs this session.", strings.TrimSpace(command))}
}
