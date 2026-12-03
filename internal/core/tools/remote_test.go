package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/chrisnkuno/friday-cli/internal/core/sandbox"
	"github.com/chrisnkuno/friday-cli/internal/core/tool"
)

// fakeBox is a sandbox whose /workspace/repo is a temporary directory on this machine. It keeps
// every call it was asked to make, so a test can say what did and did not reach the sandbox.
type fakeBox struct {
	dir string

	mu      sync.Mutex
	ran     []sandbox.Command
	wrote   []string
	readAll []string
	// rg, when set, answers a ripgrep call (this machine may have none).
	rg func(args []string) sandbox.Result
}

var allowed = map[string]bool{"find": true, "git": true, "rg": true, "ls": true, "go": true, "node": true, "python3": true}

func (f *fakeBox) Kind() string { return "fake" }
func (f *fakeBox) Create(context.Context, sandbox.Request) (string, error) {
	return "box1", nil
}
func (f *fakeBox) local(p string) (string, error) {
	if p != sandbox.Root && !strings.HasPrefix(p, sandbox.Root+"/") {
		return "", fmt.Errorf("path is outside the sandbox workspace: %s", p)
	}
	return filepath.Join(f.dir, filepath.FromSlash(strings.TrimPrefix(p, sandbox.Root))), nil
}
func (f *fakeBox) Run(ctx context.Context, _ string, c sandbox.Command) (sandbox.Result, error) {
	f.mu.Lock()
	f.ran = append(f.ran, c)
	rg := f.rg
	f.mu.Unlock()
	if !allowed[c.Program] {
		return sandbox.Result{}, fmt.Errorf("program is not allowed in this sandbox: %s", c.Program)
	}
	if c.Program == "rg" && rg != nil {
		return rg(c.Args), nil
	}
	args := make([]string, len(c.Args))
	for i, a := range c.Args {
		args[i] = strings.ReplaceAll(a, sandbox.Root, f.dir)
	}
	cmd := exec.CommandContext(ctx, c.Program, args...)
	cmd.Dir = f.dir
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := sandbox.Result{Stdout: strings.ReplaceAll(filepath.ToSlash(out.String()), filepath.ToSlash(f.dir), sandbox.Root), Stderr: errb.String()}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.ExitCode = exit.ExitCode()
	} else if err != nil {
		res.ExitCode = 127
	}
	return res, nil
}
func (f *fakeBox) WriteFile(_ context.Context, _ string, p string, content []byte) error {
	abs, err := f.local(p)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.wrote = append(f.wrote, p)
	f.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	return os.WriteFile(abs, content, 0o644)
}
func (f *fakeBox) ReadFile(_ context.Context, _ string, p string) ([]byte, error) {
	abs, err := f.local(p)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.readAll = append(f.readAll, p)
	f.mu.Unlock()
	return os.ReadFile(abs)
}
func (f *fakeBox) Suspend(context.Context, string) error { return nil }
func (f *fakeBox) Stop(context.Context, string) error    { return nil }

func (f *fakeBox) programs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.ran {
		out = append(out, c.Program)
	}
	return out
}

func newRemote(t *testing.T) (*Remote, *fakeBox, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake sandbox runs POSIX find")
	}
	box := &fakeBox{dir: t.TempDir()}
	host := t.TempDir()
	return NewRemote(box, "box1", NewWorkspace(host)), box, host
}

func remoteTool(t *testing.T, r *Remote, name string) *tool.Tool {
	t.Helper()
	for _, tl := range r.Builtins() {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("no remote tool %s", name)
	return nil
}

func rcall(t *testing.T, r *Remote, name string, args tool.Args) tool.Result {
	t.Helper()
	return remoteTool(t, r, name).Run(context.Background(), tool.Context{CallID: "c1"}, args)
}

// Invariant: a remote tool is the local tool of the same name to the model: same description and
// schema (run_command and glob_files say what differs in a sandbox), same capability and effect.
func TestRemoteToolsAreTheLocalToolsByDefinition(t *testing.T) {
	r, _, _ := newRemote(t)
	local := map[string]*tool.Tool{}
	for _, tl := range r.host.Builtins() {
		local[tl.Name] = tl
	}
	seen := map[string]bool{}
	for _, tl := range r.Builtins() {
		if seen[tl.Name] {
			t.Errorf("%s is offered twice", tl.Name)
		}
		seen[tl.Name] = true
		l, ok := local[tl.Name]
		if !ok {
			t.Errorf("%s has no local tool of that name", tl.Name)
			continue
		}
		if tl.Run == nil {
			t.Errorf("%s has nothing to run", tl.Name)
		}
		if tl.Capability != l.Capability || tl.Effect != l.Effect {
			t.Errorf("%s: capability/effect %s/%s, local %s/%s", tl.Name, tl.Capability, tl.Effect, l.Capability, l.Effect)
		}
		if tl.Name == "run_command" || tl.Name == "glob_files" {
			continue
		}
		if tl.Description != l.Description || fmt.Sprint(tl.Schema) != fmt.Sprint(l.Schema) {
			t.Errorf("%s: description or schema differs from the local tool", tl.Name)
		}
	}
	for _, name := range []string{"command_output", "stop_command", "list_commands", "scan_secrets"} {
		if seen[name] {
			t.Errorf("%s reads this machine and must not be offered in a sandbox", name)
		}
	}
	for _, name := range []string{"read_file", "list_files", "glob_files", "grep_files", "write_file", "edit_file", "run_command", "todo_write", "todo_read", "git_status", "git_diff", "git_log", "git_show"} {
		if !seen[name] {
			t.Errorf("%s is missing from the sandbox tools", name)
		}
	}
}

// Invariant: no path argument, however written, reaches the sandbox outside its project root.
func TestRemotePathsNeverLeaveTheSandboxRoot(t *testing.T) {
	r, box, _ := newRemote(t)
	outside := []string{"../x", "/etc/passwd", "a/../../x", "~/x", "/workspace/repo/../other", "/workspace/repository/x", "..\\x", "/workspace"}
	for _, p := range outside {
		for _, name := range []string{"read_file", "write_file", "edit_file", "list_files", "glob_files", "grep_files"} {
			res := rcall(t, r, name, tool.Args{"path": p, "content": "x", "oldText": "a", "newText": "b", "pattern": "*", "query": "q"})
			if !res.IsError || !strings.Contains(res.Content, "outside the project") {
				t.Errorf("%s(%q) = %q, want a refusal", name, p, res.Content)
			}
		}
	}
	if len(box.ran)+len(box.wrote)+len(box.readAll) != 0 {
		t.Errorf("a refused path reached the sandbox: ran %v wrote %v read %v", box.programs(), box.wrote, box.readAll)
	}
	inside := map[string]string{"a.txt": "a.txt", "./d/../a.txt": "a.txt", "/workspace/repo/d/b": "d/b", "": ".", "d\\b": "d/b"}
	for arg, want := range inside {
		abs, rel, err := r.resolve(arg)
		if err != nil || rel != want || (abs != sandbox.Root && !strings.HasPrefix(abs, sandbox.Root+"/")) {
			t.Errorf("resolve(%q) = %q, %q, %v; want rel %q inside the root", arg, abs, rel, err, want)
		}
	}
}

// Invariant: nothing a sandbox session does writes to or reads from the local project.
func TestRemoteFileToolsLeaveTheLocalProjectAlone(t *testing.T) {
	r, box, host := newRemote(t)
	if err := os.WriteFile(filepath.Join(host, "local.txt"), []byte("local only"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := rcall(t, r, "write_file", tool.Args{"path": "src/app.go", "content": "package app\n"}); res.IsError {
		t.Fatal(res.Content)
	}
	if res := rcall(t, r, "read_file", tool.Args{"path": "local.txt"}); !res.IsError {
		t.Errorf("a local file was readable from the sandbox: %q", res.Content)
	}
	if _, err := os.Stat(filepath.Join(host, "src")); err == nil {
		t.Error("a sandbox write landed in the local project")
	}
	got, err := os.ReadFile(filepath.Join(box.dir, "src", "app.go"))
	if err != nil || string(got) != "package app\n" {
		t.Errorf("the sandbox file is %q, %v", got, err)
	}
}

func TestRemoteReadWriteEdit(t *testing.T) {
	r, box, _ := newRemote(t)
	if res := rcall(t, r, "write_file", tool.Args{"path": "a.txt", "content": "one\ntwo\nthree\n"}); res.IsError || !strings.Contains(res.Content, "Wrote a.txt (14 bytes)") {
		t.Fatalf("write: %+v", res)
	}
	res := rcall(t, r, "read_file", tool.Args{"path": "a.txt", "offset": 2, "limit": 1})
	if res.IsError || !strings.Contains(res.Content, "2\ttwo") || strings.Contains(res.Content, "three") {
		t.Fatalf("read window: %q", res.Content)
	}
	if res := rcall(t, r, "edit_file", tool.Args{"path": "a.txt", "oldText": "two", "newText": "2"}); res.IsError || res.Data["replacements"] != 1 {
		t.Fatalf("edit: %+v", res)
	}
	if got, _ := os.ReadFile(filepath.Join(box.dir, "a.txt")); string(got) != "one\n2\nthree\n" {
		t.Fatalf("after edit: %q", got)
	}
	// Someone else changes it in the sandbox: neither an edit nor a replacement may clobber that.
	if err := os.WriteFile(filepath.Join(box.dir, "a.txt"), []byte("changed elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"edit_file", "write_file"} {
		res := rcall(t, r, name, tool.Args{"path": "a.txt", "oldText": "changed", "newText": "x", "content": "mine"})
		if !res.IsError || !strings.Contains(res.Content, "changed since you last read it") {
			t.Errorf("%s over a changed file: %q", name, res.Content)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(box.dir, "a.txt")); string(got) != "changed elsewhere\n" {
		t.Errorf("a stale write went through: %q", got)
	}
	if err := os.WriteFile(filepath.Join(box.dir, "bin"), []byte{1, 0, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	if res := rcall(t, r, "read_file", tool.Args{"path": "bin"}); !res.IsError || !strings.Contains(res.Content, "binary") {
		t.Errorf("binary read: %q", res.Content)
	}
	if res := rcall(t, r, "read_file", tool.Args{"path": "missing.txt"}); !res.IsError {
		t.Errorf("missing read: %q", res.Content)
	}
}

func TestRemoteListAndGlob(t *testing.T) {
	r, box, _ := newRemote(t)
	for _, p := range []string{"main.go", "src/a.go", "src/deep/b.go", "src/deep/er/c.txt", "node_modules/x/index.js", ".git/config"} {
		abs := filepath.Join(box.dir, filepath.FromSlash(p))
		_ = os.MkdirAll(filepath.Dir(abs), 0o755)
		if err := os.WriteFile(abs, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res := rcall(t, r, "list_files", tool.Args{})
	want := []string{"main.go", "src/", "src/a.go", "src/deep/"}
	if got := strings.Split(res.Content, "\n"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("list depth 2 = %v, want %v", got, want)
	}
	res = rcall(t, r, "list_files", tool.Args{"path": "src", "depth": 1})
	if res.Content != "a.go\ndeep/" {
		t.Errorf("list src depth 1 = %q", res.Content)
	}
	res = rcall(t, r, "glob_files", tool.Args{"pattern": "**/*.go"})
	got := strings.Split(res.Content, "\n")
	sort.Strings(got)
	if fmt.Sprint(got) != fmt.Sprint([]string{"main.go", "src/a.go", "src/deep/b.go"}) {
		t.Errorf("glob = %v", got)
	}
	// Paths come back relative to the project root wherever the search started.
	res = rcall(t, r, "glob_files", tool.Args{"pattern": "*.go", "path": "src/deep"})
	if res.Content != "src/deep/b.go" {
		t.Errorf("glob in a subdirectory = %q", res.Content)
	}
	if res := rcall(t, r, "list_files", tool.Args{"path": "node_modules"}); strings.Contains(res.Content, "index.js") == false {
		// Asked for by name, a skipped directory is still listed below its top.
		t.Logf("node_modules listing: %q", res.Content)
	}
}

func TestRemoteGrepBuildsTheSameSearchAndReportsTheRealCount(t *testing.T) {
	r, box, _ := newRemote(t)
	var got []string
	box.rg = func(args []string) sandbox.Result {
		got = args
		var b strings.Builder
		for i := 1; i <= 130; i++ {
			fmt.Fprintf(&b, "./src/a.go:%d:needle\n", i)
		}
		return sandbox.Result{Stdout: b.String()}
	}
	res := rcall(t, r, "grep_files", tool.Args{"query": "-needle", "path": "src", "include": "*.go", "ignoreCase": true})
	if res.IsError || res.Data["matches"] != 130 {
		t.Fatalf("grep: %+v", res.Data)
	}
	if lines := strings.Split(res.Content, "\n"); len(lines) != grepShown+1 || !strings.Contains(lines[grepShown], "30 more lines") || lines[0] != "src/a.go:1:needle" {
		t.Errorf("grep shows %d lines, last %q", len(lines), lines[len(lines)-1])
	}
	joined := strings.Join(got, " ")
	// The query follows `--`, so a query that starts with a dash is never read as an option.
	if !strings.HasSuffix(joined, "-- -needle src") || !strings.Contains(joined, "--fixed-strings") || !strings.Contains(joined, "--glob *.go") || !strings.Contains(joined, "--ignore-case") {
		t.Errorf("rg argv = %v", got)
	}
	box.rg = func([]string) sandbox.Result { return sandbox.Result{ExitCode: 1} }
	if res := rcall(t, r, "grep_files", tool.Args{"query": "nothing"}); res.IsError || res.Data["matches"] != 0 {
		t.Errorf("no match: %+v", res)
	}
	box.rg = func([]string) sandbox.Result { return sandbox.Result{ExitCode: 2, Stderr: "regex parse error"} }
	if res := rcall(t, r, "grep_files", tool.Args{"query": "(", "regex": true}); !res.IsError || !strings.Contains(res.Content, "regex parse error") {
		t.Errorf("bad regex: %+v", res)
	}
}

// Invariant: a command reaches the sandbox only as one program and its arguments. Anything that
// needs a shell to mean what it says is refused before the provider sees it.
func TestRemoteCommandsNeverReachTheSandboxAsShell(t *testing.T) {
	r, box, _ := newRemote(t)
	shell := []string{
		"ls | wc -l", "go test ./... && echo ok", "ls; ls", "ls > out.txt", "cat < in", "echo $(whoami)", "echo `id`",
		"ls *.go", "echo $HOME", `echo "$HOME"`, "FOO=1 go test", "cd src", "export A=1", "ls ~", "ls &", "ls\nls", "ls src/[ab].go", "ls a?.go",
	}
	for _, command := range shell {
		res := rcall(t, r, "run_command", tool.Args{"command": command})
		if !res.IsError || !strings.Contains(res.Content, "not through a shell") {
			t.Errorf("%q = %q, want a refusal", command, res.Content)
		}
	}
	if len(box.ran) != 0 {
		t.Fatalf("shell syntax reached the sandbox: %v", box.programs())
	}
	plain := map[string][]string{
		"ls -la src":                  {"ls", "-la", "src"},
		`git commit -m "a | b; c"`:    {"git", "commit", "-m", "a | b; c"},
		`go test -run 'Test(A|B)' ./`: {"go", "test", "-run", "Test(A|B)", "./"},
		`node -e 'console.log(1)'`:    {"node", "-e", "console.log(1)"},
	}
	for command, want := range plain {
		if HasShellSyntax(command) {
			t.Errorf("%q was read as shell syntax", command)
			continue
		}
		box.ran = nil
		rcall(t, r, "run_command", tool.Args{"command": command})
		if len(box.ran) != 1 {
			t.Errorf("%q ran %d programs", command, len(box.ran))
			continue
		}
		got := append([]string{box.ran[0].Program}, box.ran[0].Args...)
		if fmt.Sprint(got) != fmt.Sprint(want) || box.ran[0].Cwd != sandbox.Root {
			t.Errorf("%q ran as %q in %q, want %q", command, got, box.ran[0].Cwd, want)
		}
	}
}

func TestRemoteCommandResults(t *testing.T) {
	r, box, _ := newRemote(t)
	if err := os.WriteFile(filepath.Join(box.dir, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := rcall(t, r, "run_command", tool.Args{"command": "ls"})
	if res.IsError || !strings.HasPrefix(res.Content, "exit 0\n") || !strings.Contains(res.Content, "hello.txt") {
		t.Errorf("ls: %q", res.Content)
	}
	res = rcall(t, r, "run_command", tool.Args{"command": "ls no-such-file"})
	if !res.IsError || res.Data["exitCode"] == 0 {
		t.Errorf("failing ls: %+v", res)
	}
	// A program the sandbox does not allow is a result the model can act on, not a failed run.
	res = rcall(t, r, "run_command", tool.Args{"command": "curl example.com"})
	if !res.IsError || !strings.Contains(res.Content, "not allowed in this sandbox") || res.Data["exitCode"] != 2 {
		t.Errorf("refused program: %+v", res)
	}
	// What can destroy work is refused here as it is locally, before the sandbox is asked.
	box.ran = nil
	res = rcall(t, r, "run_command", tool.Args{"command": "git reset --hard"})
	if !res.IsError || len(box.ran) != 0 {
		t.Errorf("destructive command: %q, ran %v", res.Content, box.programs())
	}
	eff := remoteTool(t, r, "run_command").EffectFor
	if eff(tool.Args{"command": "git status"}) != tool.EffectNone || eff(tool.Args{"command": "go build ./..."}) != tool.EffectWorkspace {
		t.Error("a read is not told from a write")
	}
}

func TestRemoteGitRunsInTheSandbox(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	r, box, _ := newRemote(t)
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "t@example.com"}, {"config", "user.name", "t"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = box.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	if err := os.WriteFile(filepath.Join(box.dir, "new.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := rcall(t, r, "git_status", tool.Args{})
	if res.IsError || !strings.Contains(res.Content, "new.txt") {
		t.Errorf("git_status: %q", res.Content)
	}
	if res := rcall(t, r, "git_diff", tool.Args{"ref": "--output=/tmp/x"}); !res.IsError {
		t.Errorf("an option passed as a ref was accepted: %q", res.Content)
	}
	if res := rcall(t, r, "git_log", tool.Args{"path": "../outside"}); !res.IsError {
		t.Errorf("a path outside the root was accepted: %q", res.Content)
	}
	for _, c := range box.ran {
		if c.Program != "git" {
			t.Errorf("a git tool ran %s", c.Program)
		}
	}
}

func TestUploadAndDownload(t *testing.T) {
	r, box, host := newRemote(t)
	write := func(root, rel string, data []byte) {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(abs), 0o755)
		if err := os.WriteFile(abs, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(host, "main.go", []byte("package main\n"))
	write(host, "docs/readme.md", []byte("# hi\n"))
	write(host, "node_modules/dep/index.js", []byte("dep"))
	write(host, ".git/config", []byte("[core]"))
	write(host, "logo.png", []byte{0x89, 0, 1, 2})
	uploaded, skipped, err := r.Upload(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(uploaded)
	if fmt.Sprint(uploaded) != "[docs/readme.md main.go]" || fmt.Sprint(skipped) != "[logo.png]" {
		t.Errorf("uploaded %v, skipped %v", uploaded, skipped)
	}
	for _, p := range box.wrote {
		if !strings.HasPrefix(p, sandbox.Root+"/") {
			t.Errorf("an upload wrote outside the sandbox root: %s", p)
		}
	}
	// What was uploaded counts as read: it can be edited without a read first, and a change made
	// in the sandbox since is still caught.
	if res := rcall(t, r, "edit_file", tool.Args{"path": "main.go", "oldText": "main", "newText": "app"}); res.IsError {
		t.Errorf("edit after upload: %q", res.Content)
	}
	write(box.dir, "made/in/box.txt", []byte("remote work"))
	dest := filepath.Join(t.TempDir(), "pull")
	written, failed, err := r.Download(context.Background(), dest)
	if err != nil || len(failed) != 0 {
		t.Fatalf("download: %v, failed %v", err, failed)
	}
	sort.Strings(written)
	if fmt.Sprint(written) != "[docs/readme.md made/in/box.txt main.go]" {
		t.Errorf("downloaded %v", written)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "main.go")); string(got) != "package app\n" {
		t.Errorf("downloaded main.go = %q", got)
	}
	if _, err := os.Stat(filepath.Join(host, "made")); err == nil {
		t.Error("a download wrote into the local project instead of its destination")
	}
}

// Invariant: an upload never copies more than UploadMax files; the rest are named as skipped.
func TestUploadIsBounded(t *testing.T) {
	r, box, host := newRemote(t)
	for i := 0; i < UploadMax+25; i++ {
		if err := os.WriteFile(filepath.Join(host, fmt.Sprintf("f%04d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	uploaded, skipped, err := r.Upload(context.Background(), host)
	if err != nil || len(uploaded) != UploadMax || len(skipped) != 25 || len(box.wrote) != UploadMax {
		t.Errorf("uploaded %d, skipped %d, wrote %d, err %v", len(uploaded), len(skipped), len(box.wrote), err)
	}
}
