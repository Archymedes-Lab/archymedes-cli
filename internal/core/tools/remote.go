package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chrisnkuno/friday-cli/internal/core/policy"
	"github.com/chrisnkuno/friday-cli/internal/core/sandbox"
	"github.com/chrisnkuno/friday-cli/internal/core/tool"
)

// Remote is a session's workspace inside a sandbox (a Docker container, an E2B machine): the same
// tools by name, arguments and result shape as a local Workspace, reading and writing through a
// sandbox.Provider instead of this machine's disk. Nothing here touches the local project.
//
// A sandbox takes commands as argv, never through a shell, and its provider allows only some
// programs; that is the boundary the sandbox is for, so run_command here refuses shell syntax
// rather than pass it on as literal arguments.
type Remote struct {
	Box sandbox.Provider
	// ID is the sandbox the provider made for this session.
	ID string
	// Root is the project's directory inside the sandbox.
	Root string
	// Rules are the person's command rules, as for a local workspace.
	Rules []policy.CommandRule

	// host is a workspace on the local project: the checklist and its timings live there.
	host *Workspace
	// inside is a workspace value rooted at Root, used for what needs no disk: path arguments to
	// git, and git itself, which runs through the sandbox.
	inside *Workspace

	mu      sync.Mutex
	seen    map[string][32]byte
	written map[string]bool
}

// RemoteGuidance is what the system prompt says about commands in a sandbox.
const RemoteGuidance = "Commands run in an isolated sandbox as argv, not through a shell: pipes, redirection and command chaining are unavailable, one program per call, and only allowlisted programs (node, python3, npm, git, rg, ls, find, pytest, cargo, go, bun, uv) may run. Files live in the sandbox, not on the person's machine."

// NewRemote is the workspace of sandbox id on box, for the session whose local project is host.
func NewRemote(box sandbox.Provider, id string, host *Workspace) *Remote {
	r := &Remote{Box: box, ID: id, Root: sandbox.Root, Rules: host.Rules, host: host, seen: map[string][32]byte{}, written: map[string]bool{}}
	r.inside = &Workspace{Root: r.Root}
	r.inside.gitVia = func(ctx context.Context, argv []string) (string, error) {
		out, err := r.run(ctx, "git", argv, 60*time.Second)
		if err != nil {
			return "", err
		}
		if out.ExitCode != 0 {
			msg := strings.TrimSpace(out.Stderr)
			if msg == "" {
				msg = fmt.Sprintf("exit %d", out.ExitCode)
			}
			return "", fmt.Errorf("git: %s", msg)
		}
		return out.Stdout, nil
	}
	return r
}

// Attach makes ws the session's local workspace: the sandbox takes its command rules and shares
// its checklist, so the session reads one plan wherever the work runs.
func (r *Remote) Attach(ws *Workspace) {
	r.host, r.Rules = ws, ws.Rules
}

// Close stops the sandbox. A session that ends has nothing to resume into, and a sandbox left
// paused keeps costing the person something they cannot see.
func (r *Remote) Close(ctx context.Context) error { return r.Box.Stop(ctx, r.ID) }

// Label names the sandbox for the interface and the prompt.
func (r *Remote) Label() string { return r.Box.Kind() + ":" + r.ID + ":" + r.Root }

// Written is a copy of the files written this session.
func (r *Remote) Written() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]bool, len(r.written))
	for k := range r.written {
		out[k] = true
	}
	return out
}

// resolve turns a path argument into an absolute path inside the sandbox root and its form
// relative to it. The sandbox is Linux whatever this machine is, so paths are slash paths.
func (r *Remote) resolve(arg string) (abs, rel string, err error) {
	arg = strings.TrimSpace(strings.ReplaceAll(arg, "\\", "/"))
	if arg == "" {
		arg = "."
	}
	if strings.HasPrefix(arg, "~") {
		return "", "", fmt.Errorf("%s %w", arg, errOutside)
	}
	if path.IsAbs(arg) {
		abs = path.Clean(arg)
	} else {
		abs = path.Join(r.Root, arg)
	}
	if abs != r.Root && !strings.HasPrefix(abs, r.Root+"/") {
		return "", "", fmt.Errorf("%s %w", arg, errOutside)
	}
	if abs == r.Root {
		return abs, ".", nil
	}
	return abs, strings.TrimPrefix(abs, r.Root+"/"), nil
}

func (r *Remote) remember(rel string, content []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[rel] = sha256.Sum256(content)
}

func (r *Remote) wrote(rel string, content []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[rel] = sha256.Sum256(content)
	r.written[rel] = true
}

func (r *Remote) stale(rel string, content []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	sum, ok := r.seen[rel]
	return ok && sum != sha256.Sum256(content)
}

// run is one program in the sandbox root. A refusal by the provider's policy comes back as an
// error; the callers that show it to the model say so as a result, not as a failed run.
func (r *Remote) run(ctx context.Context, program string, args []string, timeout time.Duration) (sandbox.Result, error) {
	return r.Box.Run(ctx, r.ID, sandbox.Command{Program: program, Args: args, Cwd: r.Root, Timeout: timeout})
}

// read is a text file's bytes, with the local tool's limits.
func (r *Remote) read(ctx context.Context, abs string) ([]byte, error) {
	data, err := r.Box.ReadFile(ctx, r.ID, abs)
	if err != nil {
		return nil, err
	}
	if len(data) > 10<<20 {
		return nil, fmt.Errorf("is %d bytes; read part of it with offset and limit, or search it with grep_files", len(data))
	}
	if looksBinary(data) {
		return nil, errors.New("is a binary file")
	}
	return data, nil
}

// files is every file under dir (an absolute sandbox path), relative to dir, sorted. `find` is on
// every sandbox's allowlist and behaves the same in GNU and busybox with these arguments.
func (r *Remote) files(ctx context.Context, dir string) ([]string, error) {
	args := []string{dir, "-type", "d", "("}
	names := make([]string, 0, len(skipDirs))
	for name := range skipDirs {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		if i > 0 {
			args = append(args, "-o")
		}
		args = append(args, "-name", name)
	}
	args = append(args, ")", "-prune", "-o", "-type", "f", "-print")
	out, err := r.run(ctx, "find", args, 60*time.Second)
	if err != nil {
		return nil, err
	}
	if out.ExitCode != 0 && strings.TrimSpace(out.Stdout) == "" {
		return nil, fmt.Errorf("could not list files: %s", strings.TrimSpace(out.Stderr))
	}
	var files []string
	for _, line := range strings.Split(out.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == dir {
			continue
		}
		files = append(files, strings.TrimPrefix(line, strings.TrimSuffix(dir, "/")+"/"))
	}
	sort.Strings(files)
	return files, nil
}

// Builtins are the built-in tools on this sandbox. Each takes its name, description and schema
// from the local tool of the same name, so a prompt, a role file or a tool card written for one
// works on the other; only what runs differs. Background commands and the secret scan are not
// offered: a sandbox command runs to its end, and the scan reads this machine's files.
func (r *Remote) Builtins() []*tool.Tool {
	local := map[string]*tool.Tool{}
	for _, t := range r.host.Builtins() {
		local[t.Name] = t
	}
	over := func(name string, run func(context.Context, tool.Context, tool.Args) tool.Result) *tool.Tool {
		t := *local[name]
		t.Run, t.Preview, t.EffectFor = run, nil, nil
		return &t
	}
	glob := over("glob_files", r.globFiles)
	glob.Description = "Find files by name pattern, e.g. '**/*.go' or 'src/**/test_*.py'."
	return []*tool.Tool{
		over("read_file", r.readFile), over("list_files", r.listFiles), glob, over("grep_files", r.grepFiles),
		over("write_file", r.writeFile), over("edit_file", r.editFile),
		r.runCommand(),
		local["todo_write"], local["todo_read"],
		r.inside.gitStatus(), r.inside.gitDiff(), r.inside.gitLog(), r.inside.gitShow(),
		local["read_playbook"],
	}
}

func (r *Remote) readFile(ctx context.Context, _ tool.Context, args tool.Args) tool.Result {
	abs, rel, err := r.resolve(tool.StringArg(args, "path"))
	if err != nil {
		return tool.Error(err.Error())
	}
	data, err := r.read(ctx, abs)
	if err != nil {
		return tool.Error(fmt.Sprintf("%s %v", rel, err))
	}
	r.remember(rel, data)
	text, info, bad := readWindow(rel, data, args)
	if bad != "" {
		return tool.Error(bad)
	}
	return tool.Result{Content: text, Data: info}
}

func (r *Remote) writeFile(ctx context.Context, _ tool.Context, args tool.Args) tool.Result {
	abs, rel, err := r.resolve(tool.StringArg(args, "path"))
	if err != nil {
		return tool.Error(err.Error())
	}
	if abs == r.Root {
		return tool.Error("`path` must name a file")
	}
	content, ok := args["content"].(string)
	if !ok {
		return tool.Error("`content` must be a string")
	}
	if existing, err := r.Box.ReadFile(ctx, r.ID, abs); err == nil && r.stale(rel, existing) {
		return tool.Error(fmt.Sprintf("%s changed since you last read it. Read it again before replacing it.", rel))
	}
	if err := r.Box.WriteFile(ctx, r.ID, abs, []byte(content)); err != nil {
		return tool.Error(err.Error())
	}
	r.wrote(rel, []byte(content))
	return tool.Result{Content: fmt.Sprintf("Wrote %s (%d bytes).", rel, len(content)), Data: map[string]any{"path": rel, "bytesWritten": len(content)}}
}

func (r *Remote) editFile(ctx context.Context, _ tool.Context, args tool.Args) tool.Result {
	abs, rel, err := r.resolve(tool.StringArg(args, "path"))
	if err != nil {
		return tool.Error(err.Error())
	}
	edits, err := parseEdits(args)
	if err != nil {
		return tool.Error(err.Error())
	}
	data, err := r.read(ctx, abs)
	if err != nil {
		return tool.Error(fmt.Sprintf("%s %v", rel, err))
	}
	if r.stale(rel, data) {
		return tool.Error(fmt.Sprintf("%s changed since you last read it. Read it again, then edit.", rel))
	}
	content, count, err := applyEdits(string(data), edits)
	if err != nil {
		return tool.Error(fmt.Sprintf("%s: %v", rel, err))
	}
	if err := r.Box.WriteFile(ctx, r.ID, abs, []byte(content)); err != nil {
		return tool.Error(err.Error())
	}
	r.wrote(rel, []byte(content))
	return tool.Result{Content: fmt.Sprintf("Edited %s (%d replacement%s).", rel, count, plural(count)), Data: map[string]any{"path": rel, "replacements": count}}
}

func (r *Remote) listFiles(ctx context.Context, _ tool.Context, args tool.Args) tool.Result {
	abs, rel, err := r.resolve(tool.StringArg(args, "path"))
	if err != nil {
		return tool.Error(err.Error())
	}
	depth, ok := tool.IntArg(args, "depth")
	if !ok || depth < 1 {
		depth = 2
	}
	files, err := r.files(ctx, abs)
	if err != nil {
		return tool.Error(err.Error())
	}
	// `find -type f` lists no directories: they are the paths above each file.
	seen := map[string]bool{}
	var entries []string
	add := func(entry string) {
		if !seen[entry] {
			seen[entry] = true
			entries = append(entries, entry)
		}
	}
	for _, file := range files {
		parts := strings.Split(file, "/")
		for level := 1; level < len(parts) && level <= depth; level++ {
			add(strings.Join(parts[:level], "/") + "/")
		}
		if len(parts) <= depth {
			add(file)
		}
	}
	if len(entries) == 0 {
		return tool.Text(rel + " is empty.")
	}
	sort.Strings(entries)
	more := len(entries) > listMax
	text := strings.Join(entries[:min(len(entries), listMax)], "\n")
	if more {
		text += fmt.Sprintf("\n[first %d entries; list a subdirectory or use glob_files for the rest]", listMax)
	}
	return tool.Result{Content: text, Data: map[string]any{"path": rel, "count": min(len(entries), listMax)}}
}

func (r *Remote) globFiles(ctx context.Context, _ tool.Context, args tool.Args) tool.Result {
	pattern := strings.TrimPrefix(strings.ReplaceAll(tool.StringArg(args, "pattern"), "\\", "/"), "./")
	if pattern == "" {
		return tool.Error("`pattern` is required")
	}
	abs, rel, err := r.resolve(tool.StringArg(args, "path"))
	if err != nil {
		return tool.Error(err.Error())
	}
	files, err := r.files(ctx, abs)
	if err != nil {
		return tool.Error(err.Error())
	}
	var hits []string
	for _, file := range files {
		if MatchGlob(pattern, file) {
			hits = append(hits, path.Join(rel, file))
		}
	}
	if len(hits) == 0 {
		return tool.Text("No files match " + pattern + ".")
	}
	lines := hits
	if len(hits) > listMax {
		lines = append(append([]string{}, hits[:listMax]...), fmt.Sprintf("[%d more; narrow the pattern]", len(hits)-listMax))
	}
	return tool.Result{Content: strings.Join(lines, "\n"), Data: map[string]any{"count": len(hits)}}
}

func (r *Remote) grepFiles(ctx context.Context, _ tool.Context, args tool.Args) tool.Result {
	query := tool.StringArg(args, "query")
	if query == "" {
		return tool.Error("`query` is required")
	}
	output := tool.StringArg(args, "output")
	if output == "" {
		output = "content"
	}
	if output != "content" && output != "files" && output != "count" {
		return tool.Error("`output` must be content, files or count")
	}
	limit, ok := tool.IntArg(args, "limit")
	if !ok || limit <= 0 {
		limit = grepShown
	}
	limit = min(limit, grepMax)
	_, rel, err := r.resolve(tool.StringArg(args, "path"))
	if err != nil {
		return tool.Error(err.Error())
	}
	argv := []string{"--no-heading", "--color=never", "--max-columns=400", "--max-columns-preview"}
	if !tool.BoolArg(args, "regex") {
		argv = append(argv, "--fixed-strings")
	}
	if tool.BoolArg(args, "ignoreCase") {
		argv = append(argv, "--ignore-case")
	}
	switch output {
	case "files":
		argv = append(argv, "--files-with-matches")
	case "count":
		argv = append(argv, "--count")
	default:
		argv = append(argv, "--line-number")
		if c, _ := tool.IntArg(args, "context"); c > 0 {
			argv = append(argv, fmt.Sprintf("--context=%d", min(c, 10)))
		}
	}
	if include := tool.StringArg(args, "include"); include != "" {
		argv = append(argv, "--glob", include)
	}
	out, err := r.run(ctx, "rg", append(argv, "--", query, rel), 60*time.Second)
	if err != nil {
		return tool.Error("`grep` failed: " + err.Error())
	}
	var lines []string
	for _, line := range strings.Split(out.Stdout, "\n") {
		if line != "" {
			lines = append(lines, strings.TrimPrefix(line, "./"))
		}
	}
	if len(lines) == 0 {
		if out.ExitCode > 1 {
			return tool.Error("`grep` failed: " + strings.TrimSpace(out.Stderr))
		}
		return tool.Result{Content: "No matches for " + query + ".", Data: map[string]any{"matches": 0}}
	}
	text := strings.Join(lines[:min(limit, len(lines))], "\n")
	if len(lines) > limit {
		text += fmt.Sprintf("\n[%d more lines; narrow with path or include, or raise limit]", len(lines)-limit)
	}
	return tool.Result{Content: text, Data: map[string]any{"matches": len(lines)}}
}

func (r *Remote) runCommand() *tool.Tool {
	return &tool.Tool{
		Name:        "run_command",
		Description: "Run one program in the sandbox's project root and wait for it: builds, tests, scripts. It runs as argv, not through a shell: no pipes, redirection, chaining, globs or variables, and only the sandbox's allowlisted programs.",
		Schema: tool.ObjectSchema(map[string]any{
			"command":        map[string]any{"type": "string"},
			"timeoutSeconds": map[string]any{"type": "integer", "description": fmt.Sprintf("Default %d, max %d.", int(CommandTimeout.Seconds()), int(CommandCeiling.Seconds()))},
		}, "command"),
		Capability: tool.CapTerminal, Effect: tool.EffectWorkspace, ParallelSafe: true,
		EffectFor: func(args tool.Args) tool.Effect {
			command := tool.StringArg(args, "command")
			if command == "" {
				return tool.EffectWorkspace
			}
			if v := policy.JudgeCommand(r.Rules, command); v != nil && v.Decision == "ask" {
				return tool.EffectWorkspace
			}
			if policy.IsReadOnlyCommand(command, "linux") {
				return tool.EffectNone
			}
			return tool.EffectWorkspace
		},
		Run: func(ctx context.Context, _ tool.Context, args tool.Args) tool.Result {
			command := strings.TrimSpace(tool.StringArg(args, "command"))
			if command == "" {
				return tool.Error("`command` is required")
			}
			if refused := (&Workspace{Rules: r.Rules}).screen(command); refused != nil {
				return *refused
			}
			refuse := func(why string) tool.Result {
				return tool.Result{Content: "exit 2\n" + why, IsError: true, Data: map[string]any{"command": command, "exitCode": 2, "stdout": "", "stderr": why}}
			}
			if HasShellSyntax(command) {
				return refuse("This sandbox runs commands as argv, not through a shell. Pipes, redirection, chaining, globs and variables are unavailable: run one program per call.")
			}
			argv, err := policy.TokenizeCommand(command, "linux")
			if err != nil {
				return refuse(err.Error())
			}
			timeout := CommandTimeout
			if s, ok := tool.IntArg(args, "timeoutSeconds"); ok && s > 0 {
				timeout = min(time.Duration(s)*time.Second, CommandCeiling)
			}
			out, err := r.run(ctx, argv[0], argv[1:], timeout)
			if err != nil {
				if ctx.Err() != nil {
					return tool.Error("Command cancelled.")
				}
				// A refusal by the sandbox's policy is a fact the model can act on, not a failed run.
				return refuse(err.Error())
			}
			stdout, stderr := clip(out.Stdout), clip(out.Stderr)
			body := shellOutput{stdout: stdout, stderr: stderr}.combined()
			if body == "" {
				body = "(no output)"
			}
			data := map[string]any{"command": command, "exitCode": out.ExitCode, "stdout": stdout, "stderr": stderr}
			result := tool.Result{Content: fmt.Sprintf("exit %d\n%s", out.ExitCode, body), IsError: out.ExitCode != 0, Data: data}
			var kind tool.EvidenceKind
			if !policy.IsReadOnlyCommand(command, "linux") {
				kind = policy.ClassifyVerification(command)
				if kind == "" && policy.RunsWrittenScript(command, r.Written()) {
					kind = tool.EvidenceSmoke
				}
				if kind == "" && policy.RunsInlineAssertion(command) {
					kind = tool.EvidenceTests
				}
			}
			if kind == "" {
				return result
			}
			if out.ExitCode == 0 {
				if why := policy.RejectedVerificationReason(command, out.Stdout, out.Stderr); why != "" {
					result.Content += "\n\nFriday did not accept this as verification: " + why
					data["verificationRejectedReason"] = why
					return result
				}
				result.Evidence = &tool.Evidence{Passed: true, Kind: kind, Summary: command + " exited 0"}
			}
			data["verificationKind"] = string(kind)
			return result
		},
	}
}

// clip keeps a command's output inside the local tool's limit, the same way: its start and its end.
func clip(text string) string {
	if len(text) <= outputMax {
		return text
	}
	l := &limited{max: outputMax}
	_, _ = l.Write([]byte(text))
	return l.String()
}

var (
	shellLead = regexp.MustCompile(`^\s*(?:[A-Za-z_][A-Za-z0-9_]*=|(?:cd|export|unset|set|source|\.|umask|alias|unalias|read|eval|exec|exit|return)\s)`)
)

// HasShellSyntax reports whether a command needs a shell to mean what it says: an operator, a
// substitution, a glob, a variable, an assignment or a builtin. A port of hasShellSyntax in
// core/cli/command.ts for Linux, which every sandbox is.
func HasShellSyntax(command string) bool {
	if shellLead.MatchString(command) {
		return true
	}
	var quote rune
	escaped, tokenStart := false, true
	for _, c := range command {
		if escaped {
			escaped, tokenStart = false, false
			continue
		}
		if c == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else if quote == '"' && (c == '$' || c == '`') {
				return true
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote, tokenStart = c, false
			continue
		}
		if c == '\n' || strings.ContainsRune("*?[|&;><`$()", c) {
			return true
		}
		if tokenStart && (c == '~' || c == '#') {
			return true
		}
		tokenStart = c == ' ' || c == '\t' || c == '\r'
	}
	return false
}
