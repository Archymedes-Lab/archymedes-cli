package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chrisnkuno/friday-cli/internal/core/agents"
	"github.com/chrisnkuno/friday-cli/internal/core/codex/codextest"
	"github.com/chrisnkuno/friday-cli/internal/core/loop"
	"github.com/chrisnkuno/friday-cli/internal/core/policy"
)

func TestMain(m *testing.M) {
	if codextest.Active() {
		codextest.Main()
		return
	}
	os.Exit(m.Run())
}
func TestWarmSessionApprovalsResumeRestartAndCancel(t *testing.T) {
	exe, _ := os.Executable()
	log := filepath.Join(t.TempDir(), "rpc.log")
	var mu sync.Mutex
	var events []loop.Event
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, err := Open(ctx, Options{Root: t.TempDir(), Executable: exe, Environ: append(os.Environ(), codextest.Env+"=1", "FAKE_CODEX_LOG="+log), Resume: "codex-thread", Mode: policy.Build, Preface: "earlier conversation", Notify: func(n agents.Notice) {
		if n.Event != nil {
			mu.Lock()
			events = append(events, *n.Event)
			mu.Unlock()
		}
	}, Approve: func(context.Context, policy.Request) (policy.Decision, error) { return policy.Allow, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := s.Turn(ctx, "hello")
	if r.Result.Status != loop.Completed || r.Reply != "Codex reply." {
		t.Fatalf("reply: %+v", r)
	}
	mu.Lock()
	delta, stops := 0, 0
	for _, e := range events {
		if e.Type == loop.EventDelta {
			delta++
		}
		if e.Type == loop.EventStop {
			stops++
		}
	}
	mu.Unlock()
	if delta != 1 || stops != 1 {
		t.Fatalf("duplicate reply: %d deltas, %d stops", delta, stops)
	}
	if r = s.Turn(ctx, "approve"); r.Result.Status != loop.Completed || r.Reply != "Approved reply." {
		t.Fatalf("approval: %+v", r)
	}
	if r = s.Turn(ctx, "fail"); r.Result.Status != loop.Failed {
		t.Fatalf("failed reported as %+v", r)
	}
	if r = s.Turn(ctx, "crash"); r.Result.Status != loop.Failed {
		t.Fatalf("crash: %+v", r)
	}
	if r = s.Turn(ctx, "hello after restart"); r.Result.Status != loop.Completed {
		t.Fatalf("restart: %+v", r)
	}

	steered := make(chan agents.OutsideTurn, 1)
	go func() { steered <- s.Turn(ctx, "wait for steering") }()
	for {
		s.mu.Lock()
		ready := s.turn != nil && s.turn.id != ""
		s.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("turn did not become ready for steering")
		case <-time.After(time.Millisecond):
		}
	}
	if !s.Steer("additional context") {
		t.Fatal("steering refused")
	}
	if out := <-steered; len(out.Steers) != 1 || out.Steers[0] != "additional context" {
		t.Fatalf("steering transcript: %+v", out)
	}
	turnCtx, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if r = s.Turn(turnCtx, "wait"); r.Result.Status != loop.Cancelled {
		t.Fatalf("cancel: %+v", r)
	}
	if r = s.Turn(ctx, "hello again"); r.Result.Status != loop.Completed {
		t.Fatalf("after cancel: %+v", r)
	}
	data, _ := os.ReadFile(log)
	if strings.Count(string(data), `"method":"initialize"`) != 2 || !strings.Contains(string(data), `"method":"thread/resume"`) || strings.Count(string(data), "earlier conversation") != 1 {
		t.Fatalf("lifecycle:\n%s", data)
	}
}
func TestPolicies(t *testing.T) {
	for _, mode := range []policy.Mode{policy.Plan, policy.Build, policy.Auto, policy.Defender} {
		approval, sandbox, p := Policy(mode, "/project")
		if mode == policy.Plan {
			if approval != "never" || sandbox != "read-only" || p["type"] != "readOnly" {
				t.Fatal(mode, approval, sandbox, p)
			}
		} else if sandbox != "workspace-write" || p["type"] != "workspaceWrite" || (mode == policy.Auto && approval != "on-request") {
			t.Fatal(mode, approval, sandbox, p)
		}
	}
}

// Opt-in smoke test: authenticates and opens a real thread without sending inference.
func TestInstalledCodexHandshake(t *testing.T) {
	if os.Getenv("FRIDAY_CODEX_SMOKE") != "1" {
		t.Skip("set FRIDAY_CODEX_SMOKE=1 to check the installed Codex")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := Open(ctx, Options{Root: t.TempDir(), Executable: Find(os.Getenv), Environ: os.Environ(), Mode: policy.Plan})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Thread() == "" {
		t.Fatal("no Codex thread")
	}
}
