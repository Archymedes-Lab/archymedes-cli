// Package sandbox is somewhere other than this computer for a session's files and commands: a
// Docker container here, or a remote E2B sandbox. A provider is deliberately narrow (create, run
// one program, read and write one file, suspend, stop), so the tools built on it are the same
// whichever provider is behind them, and so the same command and file policy applies to both.
//
// It is the Go engine's port of packages/core/src/providers/contracts.ts, docker.ts, e2b.ts,
// sandbox-policy.ts, sandbox-search.ts and sandbox-templates.ts.
package sandbox

import (
	"context"
	"time"
)

// Root is where a session's project lives inside every sandbox.
const Root = "/workspace/repo"

// Request is what a new sandbox is for and how long it may live.
type Request struct {
	// TaskID names the session; it is recorded on the sandbox so its owner can be found.
	TaskID string
	// Template is the kind of sandbox: "coding" unless a provider offers others.
	Template string
	// MaxRuntime is how long the sandbox may exist, between one second and one hour.
	MaxRuntime time.Duration
}

// Command is one program run as argv, never through a shell.
type Command struct {
	Program string
	Args    []string
	// Cwd is where it runs; Root when empty.
	Cwd     string
	Timeout time.Duration
}

// Result is how a command ended. A program that fails is a result, not an error: the model reads
// its output and decides what to do.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// Provider is one kind of sandbox. Every method is safe to call from several goroutines.
type Provider interface {
	// Kind is "docker" or "e2b".
	Kind() string
	// Create starts a sandbox and returns its id.
	Create(ctx context.Context, request Request) (id string, err error)
	// Run runs one program. An error is a refusal by the policy or a failure of the sandbox
	// itself; a non-zero exit is a Result.
	Run(ctx context.Context, id string, command Command) (Result, error)
	// WriteFile writes a file at an absolute path under /workspace, creating its folders.
	WriteFile(ctx context.Context, id, path string, content []byte) error
	// ReadFile reads a file at an absolute path under /workspace.
	ReadFile(ctx context.Context, id, path string) ([]byte, error)
	// Suspend releases the sandbox between steps, keeping its files.
	Suspend(ctx context.Context, id string) error
	// Stop destroys the sandbox and everything in it.
	Stop(ctx context.Context, id string) error
}
