package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fixedNow is the clock every test runs on unless it sets its own.
var fixedNow = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

// world is one test's Env with its output captured and its folders under t.TempDir().
type world struct {
	t      *testing.T
	env    Env
	stdout *bytes.Buffer
	stderr *bytes.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()
	base := t.TempDir()
	cwd, config := filepath.Join(base, "project"), filepath.Join(base, "config")
	for _, dir := range []string{cwd, config} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w := &world{t: t, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	w.env = Env{
		Stdin: strings.NewReader(""), Stdout: w.stdout, Stderr: w.stderr,
		Cwd: cwd, ConfigDir: config, Version: "1.2.3", Environ: []string{},
		Now:      func() time.Time { return fixedNow },
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
		FetchLatest: func(context.Context, func(string) string, string) (string, error) {
			t.Error("the registry was asked, and this test did not expect it")
			return "", fmt.Errorf("unexpected")
		},
		Install: func(context.Context, func(string) string, string, string) bool {
			t.Error("an install was started, and this test did not expect it")
			return false
		},
		// Anything a test does not serve fails loudly instead of reaching the network.
		HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("the network was reached for %s, and this test did not expect it", r.URL)
		})},
	}
	return w
}

// run runs one command line and returns its exit code; it must be one of this package's.
func (w *world) run(argv ...string) int {
	w.t.Helper()
	code, handled := Run(context.Background(), argv, w.env)
	if !handled {
		w.t.Fatalf("Run(%q) was not handled", argv)
	}
	return code
}

func (w *world) out() string { return w.stdout.String() }
func (w *world) err() string { return w.stderr.String() }

func (w *world) reset() {
	w.stdout.Reset()
	w.stderr.Reset()
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// internet is a pretend network: one httptest server answers for every host, and the handler is
// told which host was asked. failing makes a host fail before any answer, with that error.
type internet struct {
	server *httptest.Server
	mu     sync.Mutex
	asked  []string // every URL asked, as the caller wrote it
	seen   []http.Header
}

// newInternet serves answer(host, path) → status and headers; a nil fail never fails.
func newInternet(t *testing.T, answer func(host, path string) (status int, headers map[string]string), fail func(host string) error) (*internet, *http.Client) {
	t.Helper()
	net := &internet{}
	net.server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		status, headers := answer(r.Header.Get("X-Asked-Host"), r.URL.Path)
		for name, value := range headers {
			rw.Header().Set(name, value)
		}
		rw.WriteHeader(status)
	}))
	t.Cleanup(net.server.Close)
	target, _ := url.Parse(net.server.URL)
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		net.mu.Lock()
		net.asked = append(net.asked, r.URL.String())
		net.seen = append(net.seen, r.Header.Clone())
		net.mu.Unlock()
		if fail != nil {
			if err := fail(r.URL.Host); err != nil {
				return nil, err
			}
		}
		clone := r.Clone(r.Context())
		clone.Header.Set("X-Asked-Host", r.URL.Host)
		clone.URL.Scheme, clone.URL.Host = target.Scheme, target.Host
		clone.Host = target.Host
		return http.DefaultTransport.RoundTrip(clone)
	})}
	return net, client
}

func (n *internet) urls() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.asked...)
}

// sessionID is a well-formed session id, distinct for each n and ordered by it.
func sessionID(n int) string {
	return fmt.Sprintf("202601%02dT%06dZ-%06x", 1+n/1_000_000%28, n%1_000_000, n%0xFFFFFF)
}

// tsMsg builds one message of a TypeScript-engine session.
func tsMsg(role, content string) map[string]any {
	return map[string]any{"role": role, "content": content}
}

// writeTS writes a TypeScript-engine session file for root.
func writeTS(t *testing.T, root, id, title string, updated time.Time, messages ...map[string]any) {
	t.Helper()
	writeTSFor(t, root, root, id, title, updated, messages...)
}

// writeTSFor writes a session file under root that says it belongs to recordedRoot.
func writeTSFor(t *testing.T, root, recordedRoot, id, title string, updated time.Time, messages ...map[string]any) {
	t.Helper()
	if messages == nil {
		messages = []map[string]any{}
	}
	record := map[string]any{
		"schemaVersion": 2, "revision": 0, "id": id, "createdAt": updated.UnixMilli(), "updatedAt": updated.UnixMilli(),
		"root": recordedRoot, "title": title, "messages": messages, "approvals": map[string]any{}, "totalRwf": 0,
	}
	writeJSON(t, filepath.Join(root, ".archymedes", "sessions", id+".json"), record)
}

// goText is one Go-engine message that is plain text.
func goText(role, text string) map[string]any {
	return map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "data": map[string]any{"text": text}}}}
}

// goToolCall is an assistant message that calls one tool.
func goToolCall(name, input string) map[string]any {
	return map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool-call", "data": map[string]any{"tool_call_id": "call-1", "tool_name": name, "input": input}}}}
}

// goToolResult is a tool's answer.
func goToolResult(text string) map[string]any {
	return map[string]any{"role": "tool", "content": []any{map[string]any{"type": "tool-result", "data": map[string]any{
		"tool_call_id": "call-1", "output": map[string]any{"type": "text", "data": map[string]any{"text": text}}}}}}
}

// writeGo writes a Go-engine session folder for root.
func writeGo(t *testing.T, root, id, title string, updated time.Time, messages ...map[string]any) {
	t.Helper()
	if messages == nil {
		messages = []map[string]any{}
	}
	dir := filepath.Join(root, ".archymedes", "go-sessions", id)
	writeJSON(t, filepath.Join(dir, "session.json"), map[string]any{
		"id": id, "title": title, "cwd": root, "createdAt": updated.Format(time.RFC3339Nano), "updatedAt": updated.Format(time.RFC3339Nano),
	})
	writeJSON(t, filepath.Join(dir, "root.json"), messages)
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(data))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// mustContain fails unless text has every want.
func mustContain(t *testing.T, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// mustNotContain fails if text has any of the unwanted.
func mustNotContain(t *testing.T, text string, unwanted ...string) {
	t.Helper()
	for _, bad := range unwanted {
		if bad != "" && strings.Contains(text, bad) {
			t.Errorf("found %q, which must not appear, in:\n%s", bad, text)
		}
	}
}
