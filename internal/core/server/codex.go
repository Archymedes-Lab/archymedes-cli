package server

import (
	"context"

	"github.com/chrisnkuno/friday-cli/internal/core/agents"
	"github.com/chrisnkuno/friday-cli/internal/core/claude"
	"github.com/chrisnkuno/friday-cli/internal/core/codex"
	"github.com/chrisnkuno/friday-cli/internal/core/loop"
	"github.com/chrisnkuno/friday-cli/internal/core/policy"
	"github.com/chrisnkuno/friday-cli/internal/core/thread"
)

func (sess *session) codexOutside() *codex.Session {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.codex
}
func (sess *session) setCodexOutside(c *codex.Session) {
	sess.mu.Lock()
	sess.codex = c
	sess.mu.Unlock()
}

func (s *Server) openCodex(ctx context.Context, sess *session, model string) (*codex.Session, error) {
	meta, messages := sess.core.Meta(), sess.core.Messages()
	preface := claude.Preface(messages)
	if meta.CodexThread != "" {
		seen, ok := meta.EngineSeen[codex.Provider]
		if !ok {
			seen = len(messages)
		}
		preface = claude.Since(messages, seen)
	}
	opts := codex.Options{
		Root: sess.cwd, Executable: codex.Find(sess.env.Get), Environ: s.opts.Environ, Mode: sess.core.Mode(), Model: model, Resume: meta.CodexThread, Preface: preface,
		Transcript: func() string { return claude.Preface(sess.core.Messages()) },
		Effort:     func() string { return s.env().Get("ARCHYMEDES_REASONING") },
		Notify:     func(n agents.Notice) { s.publish(sess.id, n) },
		Approve: func(ctx context.Context, r policy.Request) (policy.Decision, error) {
			return s.askPermission(ctx, sess.id, r)
		},
	}
	if s.questions.Load() {
		opts.Ask = func(ctx context.Context, question string, options []string, multi bool) (string, error) {
			return s.askQuestion(ctx, sess.id, question, options, multi)
		}
	}
	return codex.Open(ctx, opts)
}
func (s *Server) codexTurn(ctx context.Context, p acceptedPrompt, c *codex.Session) loop.Result {
	result := p.sess.core.Outside(ctx, p.accepted, p.text, func(ctx context.Context) agents.OutsideTurn { return c.Turn(ctx, p.text, p.files...) })
	seen, id := len(p.sess.core.Messages()), c.Thread()
	_ = p.sess.core.UpdateMeta(func(m *thread.Meta) {
		m.CodexThread = id
		if m.EngineSeen == nil {
			m.EngineSeen = map[string]int{}
		}
		m.EngineSeen[codex.Provider] = seen
	})
	return result
}
