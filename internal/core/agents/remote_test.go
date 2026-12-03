package agents

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/fantasy"

	"github.com/chrisnkuno/friday-cli/internal/core/loop"
	"github.com/chrisnkuno/friday-cli/internal/core/policy"
	"github.com/chrisnkuno/friday-cli/internal/core/sandbox"
	"github.com/chrisnkuno/friday-cli/internal/core/tools"
)

// memoryBox is a sandbox held in memory: its files, and how often it was stopped.
type memoryBox struct {
	mu      sync.Mutex
	files   map[string]string
	stopped int
	ran     []string
}

func (b *memoryBox) Kind() string { return "memory" }
func (b *memoryBox) Create(context.Context, sandbox.Request) (string, error) {
	return "m1", nil
}
func (b *memoryBox) Run(_ context.Context, _ string, c sandbox.Command) (sandbox.Result, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ran = append(b.ran, c.Program)
	return sandbox.Result{}, nil
}
func (b *memoryBox) WriteFile(_ context.Context, _ string, path string, content []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.files[path] = string(content)
	return nil
}
func (b *memoryBox) ReadFile(_ context.Context, _ string, path string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	text, ok := b.files[path]
	if !ok {
		return nil, errors.New("no such file")
	}
	return []byte(text), nil
}
func (b *memoryBox) Suspend(context.Context, string) error { return nil }
func (b *memoryBox) Stop(context.Context, string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped++
	return nil
}

// Invariant: a session given a sandbox works only there. Its file tools write to the sandbox and
// never to the local project, the model is offered no tool that acts on this machine's processes,
// it is told where it is, and the sandbox is stopped exactly once when the session closes.
func TestASandboxSessionWorksInTheSandboxAndStopsItOnClose(t *testing.T) {
	root := t.TempDir()
	box := &memoryBox{files: map[string]string{}}
	var offered []string
	var system string
	step := 0
	h := newHarness(t, root, policy.Build, func(model string, call fantasy.Call) reply {
		if model != "big" {
			return reply{text: "title"}
		}
		step++
		if step == 1 {
			for _, tl := range call.Tools {
				offered = append(offered, tl.GetName())
			}
			system = textOf(call.Prompt[0])
			return reply{calls: [][2]string{{"write_file", `{"path":"notes/a.txt","content":"from the sandbox"}`}}}
		}
		return reply{text: "done"}
	})
	h.cfg.Remote = tools.NewRemote(box, "m1", tools.NewWorkspace(root))
	s, err := Create(context.Background(), h.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	h.prompt(s, "write a note")
	if got := box.files[sandbox.Root+"/notes/a.txt"]; got != "from the sandbox" {
		t.Errorf("the sandbox holds %q for the note; files: %v", got, box.files)
	}
	if _, err := os.Stat(filepath.Join(root, "notes")); err == nil {
		t.Error("a sandbox session wrote into the local project")
	}
	for _, name := range []string{"command_output", "stop_command", "list_commands"} {
		if slices.Contains(offered, name) {
			t.Errorf("%s acts on this machine and was offered in a sandbox session", name)
		}
	}
	for _, name := range []string{"read_file", "write_file", "edit_file", "run_command", "grep_files"} {
		if !slices.Contains(offered, name) {
			t.Errorf("%s was not offered: %v", name, offered)
		}
	}
	if !strings.Contains(system, sandbox.Root) || !strings.Contains(system, "not through a shell") {
		t.Errorf("the system prompt does not say the work is in a sandbox:\n%s", system)
	}
	if box.stopped != 0 {
		t.Fatalf("the sandbox was stopped %d times before the session closed", box.stopped)
	}
	s.Close()
	if box.stopped != 1 {
		t.Errorf("the sandbox was stopped %d times on close, want once", box.stopped)
	}
}

// Invariant: with a pace that pauses between turns, a turn never starts sooner than the pause
// after the one before it ended; the first turn does not wait, and a cancelled wait runs nothing.
func TestAPacedSessionPausesBetweenTurns(t *testing.T) {
	const pause = 150 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		s := Session{cfg: Config{Cooldown: pause}}
		started := time.Now()
		if !s.cooled(context.Background()) || time.Since(started) != 0 {
			t.Fatal("cooldown delayed the first turn")
		}
	})
	var starts []time.Time
	h := newHarness(t, t.TempDir(), policy.Build, func(model string, _ fantasy.Call) reply {
		if model == "big" {
			starts = append(starts, time.Now())
		}
		return reply{text: "ok"}
	})
	h.cfg.Cooldown = pause
	s := h.create()
	h.prompt(s, "one")
	s.turnMu.Lock()
	ended := s.lastTurnEnd
	s.turnMu.Unlock()
	h.prompt(s, "two")
	if len(starts) != 2 {
		t.Fatalf("expected two model calls, got %d", len(starts))
	}
	if gap := starts[1].Sub(ended); gap < pause {
		t.Errorf("the second turn started %s after the first ended, sooner than the pause", gap)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := s.Prompt(ctx, s.Accept(), "three")
	if res.Status != loop.Cancelled || len(starts) != 2 {
		t.Errorf("a turn cancelled while it waited ended %s after %d model calls", res.Status, len(starts))
	}
}
