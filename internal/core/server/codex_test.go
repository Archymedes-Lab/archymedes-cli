package server

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/chrisnkuno/friday-cli/internal/core/codex/codextest"
	"github.com/chrisnkuno/friday-cli/internal/core/llm"
)

func TestCodexOnGoSwitchesAndResumesWithTranscript(t *testing.T) {
	exe, _ := os.Executable()
	root, config := t.TempDir(), t.TempDir()
	log := filepath.Join(t.TempDir(), "codex.log")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var calls atomic.Int64
	opts := Options{Cwd: root, ConfigDir: config, Provider: "groq", Environ: append(os.Environ(), "ARCHYMEDES_CODEX_PATH="+exe, codextest.Env+"=1", "FAKE_CODEX_LOG="+log, "GROQ_API_KEY=test", "ARCHYMEDES_TITLES=off"), Forward: noForward(t), Open: func(_ context.Context, _ llm.Selection, _ llm.Env, id string) (fantasy.LanguageModel, error) {
		return countingModel{id: id, calls: &calls}, nil
	}}
	s := New(io.Discard, opts)
	defer s.closeAll()
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	result, err := s.newSession(ctx, raw(map[string]any{"cwd": root}), false)
	if err != nil {
		t.Fatal(err)
	}
	id := result.(map[string]any)["sessionId"].(string)
	sess := s.session(id)
	prompt := func(server *Server, text string) {
		p, err := server.acceptPrompt(raw(map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": text}}}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = server.prompt(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	switchTo := func(provider, model string) {
		if _, err := s.setModel(ctx, raw(map[string]any{"sessionId": id, "provider": provider, "model": model})); err != nil {
			t.Fatal(err)
		}
	}
	prompt(s, "hello native")
	switchTo("codex", "default")
	if info := s.info(sess); info["engine"] != "go" || info["provider"] != "codex" {
		t.Fatal(info)
	}
	prompt(s, "hello codex")
	if meta := sess.core.Meta(); meta.CodexThread != "codex-thread" || meta.EngineSeen["codex"] == 0 {
		t.Fatal(meta)
	}
	switchTo("groq", "llama")
	prompt(s, "native again")
	switchTo("codex", "fake-model")
	prompt(s, "hello codex again")
	data, _ := os.ReadFile(log)
	if !strings.Contains(string(data), "User: hello native") || !strings.Contains(string(data), "User: native again") || !strings.Contains(string(data), `"method":"thread/resume"`) {
		t.Fatalf("handoff: %s", data)
	}
	s.closeAll()
	opts.Provider = ""
	s2 := New(io.Discard, opts)
	defer s2.closeAll()
	if _, err = s2.newSession(ctx, raw(map[string]any{"cwd": root, "sessionId": id}), true); err != nil {
		t.Fatal(err)
	}
	if info := s2.info(s2.session(id)); info["provider"] != "codex" {
		t.Fatal(info)
	}
	prompt(s2, "hello resumed")
	if text := textOf(s2.session(id).core.Messages()[1]); text != "answered" {
		t.Fatalf("original transcript lost: %q", text)
	}
}
