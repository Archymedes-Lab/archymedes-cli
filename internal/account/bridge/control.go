package bridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/chrisnkuno/friday-cli/internal/account/jsjson"
)

// Housekeeping the server asks of the sandbox: clone the repository, make the working branch, push
// it, and list the workspace's files for the phone. Git runs here, as a request over the bridge,
// because the server cannot run commands in a sandbox and because the credential then never has to
// be written anywhere.
//
// The credential. A token arrives in the request, is handed to the one git process through its
// environment (GIT_CONFIG_*, git's own way to pass a config value without a file), and is gone when
// it exits: not in .git/config, not in the remote URL, not in the bridge's own environment, and
// scrubbed from anything sent back.
//
// The arguments come from a server we trust but are still checked as if they did not: a name that
// starts with `-` would be read by git as an option, so every ref and URL is matched against what
// it may be, and `--` ends options before any path.

// Exec runs one command and reports how it ended.
type Exec func(ctx context.Context, file string, args []string, dir string, env []string, timeout time.Duration) (code int, stdout, stderr string)

// ControlContext is where a control request runs.
type ControlContext struct {
	// Cwd is the agent's working directory: a clone goes into it, and every other operation runs in it.
	Cwd  string
	Env  []string
	Exec Exec
}

// Result is the answer to a control request. Detail is a string or a JSON value (jsjson).
type Result struct {
	OK     bool
	Detail any
}

var (
	refName   = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
	githubURL = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}?(?:\.git)?$`)
)

const gitTimeout = 10 * time.Minute

func safeRef(name string) bool {
	return refName.MatchString(name) && !strings.HasPrefix(name, "-") && !strings.Contains(name, "..")
}

func defaultExec(ctx context.Context, file string, args []string, dir string, env []string, timeout time.Duration) (int, string, string) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, file, args...)
	cmd.Dir, cmd.Env = dir, env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return 0, stdout.String(), stderr.String()
	}
	code := 1
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		code = exit.ExitCode()
	}
	if stderr.Len() == 0 {
		return code, stdout.String(), err.Error()
	}
	return code, stdout.String(), stderr.String()
}

func basicToken(token string) string {
	return base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
}

// TokenEnvironment is GIT_CONFIG_* carrying an HTTP header with the token, for GitHub only.
func TokenEnvironment(token string) []string {
	if token == "" {
		return nil
	}
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic " + basicToken(token),
		"GIT_TERMINAL_PROMPT=0",
	}
}

// scrub removes the token from anything that is about to be shown to a person.
func scrub(text, token string) string {
	if token != "" {
		text = strings.ReplaceAll(strings.ReplaceAll(text, token, "***"), basicToken(token), "***")
	}
	return strings.TrimSpace(text)
}

// RunControl answers one request: clone, branch, push, status or files.
func RunControl(ctx context.Context, op string, args *jsjson.Object, cc ControlContext) Result {
	run := cc.Exec
	if run == nil {
		run = defaultExec
	}
	text := func(key string) string { s, _ := args.String(key); return s }
	token := text("token")
	git := func(gitArgs []string, useToken bool) (bool, string) {
		env := append([]string{}, cc.Env...)
		if useToken {
			env = append(env, TokenEnvironment(token)...)
		}
		env = append(env, "GIT_TERMINAL_PROMPT=0")
		code, stdout, stderr := run(ctx, "git", gitArgs, cc.Cwd, env, gitTimeout)
		var parts []string
		for _, part := range []string{stdout, stderr} {
			if part != "" {
				parts = append(parts, part)
			}
		}
		return code == 0, scrub(strings.Join(parts, "\n"), token)
	}

	switch op {
	case "clone":
		url := text("url")
		if !githubURL.MatchString(url) {
			return Result{false, "clone needs an https://github.com/<owner>/<repo> URL"}
		}
		branch := text("branch")
		if branch != "" && !safeRef(branch) {
			return Result{false, "that branch name is not allowed"}
		}
		// Into the agent's own directory, which must be empty: a clone never merges with, or
		// overwrites, work that is already there.
		if err := os.MkdirAll(cc.Cwd, 0o755); err != nil {
			return Result{false, err.Error()}
		}
		if names, err := readNames(cc.Cwd); err != nil {
			return Result{false, err.Error()}
		} else if len(names) > 0 {
			return Result{false, "the workspace is not empty"}
		}
		gitArgs := []string{"clone"}
		if branch != "" {
			gitArgs = append(gitArgs, "--branch", branch)
		}
		if ok, out := git(append(gitArgs, "--", url, "."), true); !ok {
			return Result{false, out}
		}
		return Result{true, jsjson.NewObject("dir", cc.Cwd)}
	case "branch":
		name := text("name")
		if !safeRef(name) {
			return Result{false, "that branch name is not allowed"}
		}
		if ok, out := git([]string{"checkout", "-b", name}, false); !ok {
			return Result{false, out}
		}
		return Result{true, jsjson.NewObject("branch", name)}
	case "push":
		branch := text("branch")
		if !safeRef(branch) {
			return Result{false, "push needs a branch name"}
		}
		if token == "" {
			return Result{false, "push needs a token"}
		}
		ok, out := git([]string{"push", "--set-upstream", "origin", "--", branch + ":" + branch}, true)
		return Result{ok, out}
	case "status":
		ok, out := git([]string{"status", "--porcelain=v1", "--branch"}, false)
		return Result{ok, out}
	case "files":
		var listing Listing
		var problem string
		if recent, _ := args.Get("recent"); recent == true {
			listing, problem = RecentFiles(cc.Cwd)
		} else {
			listing, problem = ListFolder(cc.Cwd, text("path"))
		}
		if problem != "" {
			return Result{false, problem}
		}
		return Result{true, listing.object()}
	}
	short := []rune(op)
	if len(short) > 40 {
		short = short[:40]
	}
	return Result{false, "unknown operation '" + string(short) + "'"}
}

// ---------------------------------------------------------------- files

// FileEntry is one file or folder of the workspace.
type FileEntry struct {
	Name, Path string
	Dir        bool
	Size       int64
	ModifiedAt int64 // milliseconds since the epoch
}

// Listing is one folder's entries, or the newest files anywhere.
type Listing struct {
	Path    string
	Entries []FileEntry
}

func (l Listing) object() *jsjson.Object {
	entries := make([]any, len(l.Entries))
	for i, e := range l.Entries {
		entries[i] = jsjson.NewObject("name", e.Name, "path", e.Path, "dir", e.Dir, "size", float64(e.Size), "modifiedAt", float64(e.ModifiedAt))
	}
	return jsjson.NewObject("path", l.Path, "entries", entries)
}

const (
	maxEntries  = 500
	recentLimit = 60
	recentDepth = 5
)

// skipped are folders a person never wants to scroll through in "recent": tool caches, dependencies, VCS.
var skipped = map[string]bool{"node_modules": true, ".git": true, ".venv": true, "venv": true, "__pycache__": true, ".cache": true, ".next": true, "dist": true, "build": true, ".archymedes": true}

func readNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdirnames(-1)
}

func millis(t time.Time) int64 { return (t.UnixNano() + 500_000) / 1_000_000 }

// workspaceRoot is the workspace folder, made if the agent has not written anything yet, with symlinks resolved.
func workspaceRoot(cwd string) (string, error) {
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(cwd)
}

func relative(root, full string) string {
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

// ListFolder is one folder of the workspace, folders first, then the newest files. The server has
// already refused `..` and absolute paths; this checks again after resolving symlinks, because the
// agent can make a link that points anywhere. The second result says what is wrong, "" when nothing.
func ListFolder(cwd, rel string) (Listing, string) {
	root, err := workspaceRoot(cwd)
	if err != nil {
		return Listing{}, err.Error()
	}
	if strings.HasPrefix(rel, "/") {
		return Listing{}, "that path is outside the workspace"
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." {
			return Listing{}, "that path is outside the workspace"
		}
	}
	dir := root
	if rel != "" {
		if dir, err = filepath.EvalSymlinks(filepath.Join(root, rel)); err != nil {
			return Listing{}, "there is no such folder"
		}
	}
	if dir != root && !strings.HasPrefix(dir, root+string(filepath.Separator)) {
		return Listing{}, "that path is outside the workspace"
	}
	names, err := readNames(dir)
	if err != nil {
		return Listing{}, "that is not a folder"
	}
	if len(names) > maxEntries*2 {
		names = names[:maxEntries*2]
	}
	entries := []FileEntry{}
	for _, name := range names {
		if name == ".git" {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		entry := FileEntry{Name: name, Path: relative(root, filepath.Join(dir, name)), Dir: info.IsDir(), ModifiedAt: millis(info.ModTime())}
		if !entry.Dir {
			entry.Size = info.Size()
		}
		entries = append(entries, entry)
	}
	order := collate.New(language.English)
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.Dir != b.Dir {
			return a.Dir
		}
		if a.Dir {
			return order.CompareString(a.Name, b.Name) < 0
		}
		return a.ModifiedAt > b.ModifiedAt
	})
	if len(entries) > maxEntries {
		entries = entries[:maxEntries]
	}
	return Listing{Path: relative(root, dir), Entries: entries}, ""
}

// RecentFiles is the newest files anywhere in the workspace (a few levels down): what the agent
// just made, without hunting for it.
func RecentFiles(cwd string) (Listing, string) {
	root, err := workspaceRoot(cwd)
	if err != nil {
		return Listing{}, err.Error()
	}
	found := []FileEntry{}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		f, err := os.Open(dir)
		if err != nil {
			return
		}
		items, _ := f.ReadDir(-1)
		_ = f.Close()
		for _, item := range items {
			if len(found) >= maxEntries*4 {
				return
			}
			full := filepath.Join(dir, item.Name())
			hidden := strings.HasPrefix(item.Name(), ".")
			if item.IsDir() {
				if depth < recentDepth && !skipped[item.Name()] && !hidden {
					walk(full, depth+1)
				}
			} else if item.Type().IsRegular() && !hidden {
				if info, err := os.Stat(full); err == nil {
					found = append(found, FileEntry{Name: item.Name(), Path: relative(root, full), Size: info.Size(), ModifiedAt: millis(info.ModTime())})
				}
			}
		}
	}
	walk(root, 0)
	sort.SliceStable(found, func(i, j int) bool { return found[i].ModifiedAt > found[j].ModifiedAt })
	if len(found) > recentLimit {
		found = found[:recentLimit]
	}
	return Listing{Path: "", Entries: found}, ""
}
