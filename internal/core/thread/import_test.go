package thread

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
)

// ---- helpers ----

const (
	fxSnapshot  = "20261020T140010Z-snap01"
	fxJournal   = "20261020T140011Z-jrnl02"
	fxCompacted = "20261020T140012Z-cmpc03"
	fxImages    = "20261020T140013Z-imgs04"
)

// tsProject is an empty project directory, as the TypeScript loader would name it (symlinks resolved).
func tsProject(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// installFixture copies a session the TypeScript writer really wrote (testdata/ts-sessions, made by
// saveSession and appendSessionStep) into root, with its recorded root set to this project.
func installFixture(t *testing.T, root, id string) {
	t.Helper()
	quoted, _ := json.Marshal(root)
	for _, suffix := range []string{".json", ".steps.jsonl"} {
		data, err := os.ReadFile(filepath.Join("testdata", "ts-sessions", id+suffix))
		if errors.Is(err, fs.ErrNotExist) && suffix != ".json" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		data = bytes.ReplaceAll(data, []byte(`"{root}"`), quoted)
		writeTSFile(t, root, id+suffix, data)
	}
}

func writeTSFile(t *testing.T, root, name string, data []byte) {
	t.Helper()
	dir := TypeScriptDirectory(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// jsJSON is JSON as JSON.stringify writes it: no HTML escaping, no trailing newline.
func jsJSON(t testing.TB, value any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

type tsMessages = []any

// writeTSRecord writes a snapshot in the TypeScript record's shape; extra overrides or adds fields.
func writeTSRecord(t *testing.T, root, id string, messages tsMessages, updatedAt int64, extra map[string]any) {
	t.Helper()
	record := map[string]any{
		"schemaVersion": 2, "revision": 1, "id": id, "createdAt": updatedAt - 1000, "updatedAt": updatedAt,
		"root": root, "title": "generated", "messages": messages, "mode": "build", "approvals": map[string]any{}, "totalRwf": 0,
	}
	for k, v := range extra {
		record[k] = v
	}
	writeTSFile(t, root, id+".json", append(jsJSON(t, record), '\n'))
}

type journalLine struct {
	Base      int    `json:"base"`
	Seq       int    `json:"seq"`
	From      int    `json:"from"`
	Append    []any  `json:"append"`
	Title     string `json:"title"`
	UpdatedAt int64  `json:"updatedAt"`
}

// journalEntry is one line as appendSessionStep writes it: the entry, then its own hash.
func journalEntry(t testing.TB, line journalLine) []byte {
	t.Helper()
	if line.Append == nil {
		line.Append = []any{}
	}
	body := jsJSON(t, line)
	sum := sha256.Sum256(body)
	out := append([]byte{}, body[:len(body)-1]...)
	out = append(out, []byte(`,"hash":"`+hex.EncodeToString(sum[:])+`"}`)...)
	return append(out, '\n')
}

func tsUser(text string) map[string]any { return map[string]any{"role": "user", "content": text} }
func tsAssistant(text string) map[string]any {
	return map[string]any{"role": "assistant", "content": text}
}
func tsCalls(text string, ids ...string) map[string]any {
	calls := []any{}
	for _, id := range ids {
		calls = append(calls, map[string]any{"id": id, "name": "read_file", "arguments": map[string]any{"path": id}})
	}
	return map[string]any{"role": "assistant", "content": text, "toolCalls": calls}
}
func tsResult(id, text string) map[string]any {
	return map[string]any{"role": "tool", "toolCallId": id, "name": "read_file", "content": text}
}
func tsInternal(m map[string]any) map[string]any { m["internal"] = true; return m }

// treeBytes is every file under dir, by relative path.
func treeBytes(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// nothingImported fails if anything at all is left under the Go store.
func nothingImported(t *testing.T, root string) {
	t.Helper()
	entries, _ := os.ReadDir(Directory(root))
	for _, e := range entries {
		t.Errorf("left on disk after a failed import: %s", e.Name())
	}
}

type line struct{ role, text string }

// spoken is the text of every user and assistant message, in order.
func spoken(messages []fantasy.Message) []line {
	var out []line
	for _, m := range messages {
		if m.Role != fantasy.MessageRoleUser && m.Role != fantasy.MessageRoleAssistant {
			continue
		}
		for _, part := range m.Content {
			if text, ok := part.(fantasy.TextPart); ok {
				out = append(out, line{string(m.Role), text.Text})
			}
		}
	}
	return out
}

// checkValid is the store's validity, held strictly: only user, assistant and tool messages; no
// empty message or blank text; every tool call has exactly one result, in the tool message right
// after its assistant message, and every result answers exactly one call there; and thread.Complete
// has nothing left to drop.
func checkValid(messages []fantasy.Message) error {
	seenCalls := map[string]bool{}
	var open map[string]bool // calls of the assistant message just before, not yet answered
	for i, m := range messages {
		if len(m.Content) == 0 {
			return fmt.Errorf("message %d is empty", i)
		}
		pending := open
		open = nil
		switch m.Role {
		case fantasy.MessageRoleUser:
			if len(pending) > 0 {
				return fmt.Errorf("message %d: a user message follows calls without results", i)
			}
			for _, part := range m.Content {
				text, ok := part.(fantasy.TextPart)
				if !ok || strings.TrimSpace(text.Text) == "" {
					return fmt.Errorf("message %d: user part %#v", i, part)
				}
			}
		case fantasy.MessageRoleAssistant:
			if len(pending) > 0 {
				return fmt.Errorf("message %d: an assistant message follows calls without results", i)
			}
			calls := map[string]bool{}
			for _, part := range m.Content {
				switch p := part.(type) {
				case fantasy.TextPart:
					if strings.TrimSpace(p.Text) == "" {
						return fmt.Errorf("message %d: blank assistant text", i)
					}
				case fantasy.ToolCallPart:
					var input map[string]any
					if p.ToolCallID == "" || p.ToolName == "" || json.Unmarshal([]byte(p.Input), &input) != nil || input == nil {
						return fmt.Errorf("message %d: bad call %#v", i, p)
					}
					if seenCalls[p.ToolCallID] {
						return fmt.Errorf("message %d: call id %q used twice", i, p.ToolCallID)
					}
					seenCalls[p.ToolCallID] = true
					calls[p.ToolCallID] = true
				default:
					return fmt.Errorf("message %d: assistant part %#v", i, part)
				}
			}
			if len(calls) > 0 {
				open = calls
			}
		case fantasy.MessageRoleTool:
			if len(pending) == 0 {
				return fmt.Errorf("message %d: results with no calls before them", i)
			}
			for _, part := range m.Content {
				p, ok := part.(fantasy.ToolResultPart)
				if !ok || !pending[p.ToolCallID] {
					return fmt.Errorf("message %d: result %#v answers no open call", i, part)
				}
				if p.Output == nil {
					return fmt.Errorf("message %d: result without output", i)
				}
				delete(pending, p.ToolCallID)
			}
			if len(pending) > 0 {
				return fmt.Errorf("message %d: calls left without a result: %v", i, pending)
			}
		default:
			return fmt.Errorf("message %d: role %q", i, m.Role)
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("the last message's calls have no results")
	}
	if done := Complete(messages); len(done) != len(messages) {
		return fmt.Errorf("Complete dropped %d messages", len(messages)-len(done))
	} else {
		for i := range done {
			if len(done[i].Content) != len(messages[i].Content) {
				return fmt.Errorf("Complete dropped parts of message %d", i)
			}
		}
	}
	return nil
}

func mustImport(t *testing.T, root, id string) (*Store, Meta, []fantasy.Message) {
	t.Helper()
	store, err := ImportTypeScript(root, id)
	if err != nil {
		t.Fatalf("import %s: %v", id, err)
	}
	meta, err := store.Meta()
	if err != nil {
		t.Fatal(err)
	}
	messages, err := store.Messages(Root)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkValid(messages); err != nil {
		t.Fatalf("imported conversation is not valid: %v", err)
	}
	return store, meta, messages
}

func wantSpoken(t *testing.T, messages []fantasy.Message, want ...line) {
	t.Helper()
	if got := spoken(messages); !reflect.DeepEqual(got, want) {
		t.Fatalf("spoken =\n%q\nwant\n%q", got, want)
	}
}

// ---- functional: one behaviour each ----

func TestImportSnapshotOnlyRecord(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxSnapshot)
	before := treeBytes(t, TypeScriptDirectory(root))
	store, meta, messages := mustImport(t, root, fxSnapshot)

	if store.Dir() != filepath.Join(Directory(root), fxSnapshot) {
		t.Fatalf("dir = %s", store.Dir())
	}
	if !reflect.DeepEqual(before, treeBytes(t, TypeScriptDirectory(root))) {
		t.Fatal("the TypeScript record was changed")
	}
	if len(messages) != 4 {
		t.Fatalf("messages = %d, want user, assistant, results, assistant (no system)", len(messages))
	}
	wantSpoken(t, messages,
		line{"user", "Fix the word counter — it miscounts “naïve café” ☕"},
		line{"assistant", "I'll read the file first."},
		line{"assistant", "The split is on single spaces; I will use a Unicode-aware pattern."})
	first, second := messages[1].Content[1].(fantasy.ToolCallPart), messages[1].Content[2].(fantasy.ToolCallPart)
	if first.ToolCallID != "call-1" || first.ToolName != "read_file" || first.Input != `{"path":"src/wordcount.js"}` {
		t.Fatalf("first call = %#v", first)
	}
	if second.ToolCallID != "call-2" || second.ToolName != "list_files" || second.Input != `{"path":"./src/","depth":2}` {
		t.Fatalf("second call = %#v", second)
	}
	result := messages[2].Content[1].(fantasy.ToolResultPart)
	if text, ok := result.Output.(fantasy.ToolResultOutputContentText); !ok || result.ToolCallID != "call-2" || text.Text != "src/app.js\nsrc/wordcount.js" {
		t.Fatalf("second result = %#v", result)
	}

	if meta.ID != fxSnapshot || meta.Title != "Fix the word counter" || meta.Cwd != root {
		t.Fatalf("meta = %+v", meta)
	}
	if meta.Provider != "anthropic" || meta.Model != "claude-sonnet-4-5" || meta.Mode != "auto" {
		t.Fatalf("provider, model, mode = %q %q %q", meta.Provider, meta.Model, meta.Mode)
	}
	if !meta.CreatedAt.Equal(time.UnixMilli(1792504810000)) || !meta.UpdatedAt.Equal(time.UnixMilli(1796238385901)) {
		t.Fatalf("times = %v, %v", meta.CreatedAt, meta.UpdatedAt)
	}
	wantApprovals := map[string]string{
		"archymedes-approval-v2:a9b5974e1905a0c045e21ef7d4b9f20c885d4a0d2d6641897907b9da8b76dd9e": "allow",
		"run_command": "deny",
	}
	if !reflect.DeepEqual(meta.Approvals, wantApprovals) {
		t.Fatalf("approvals = %v", meta.Approvals)
	}
	// The record's engineSeen counted 4 TypeScript messages (system, user, assistant, the first of
	// two results): of the imported ones, only the user and assistant messages lie wholly in that.
	if meta.ClaudeSession != "0b7c1f9e-claude" || meta.EngineSeen["claude"] != 2 {
		t.Fatalf("claude = %q seen %v", meta.ClaudeSession, meta.EngineSeen)
	}
	if meta.Usage != nil || meta.ModelCalls != 0 {
		t.Fatalf("usage = %+v: the TypeScript record holds no token totals", meta.Usage)
	}
	threads, err := store.Threads()
	if err != nil || len(threads) != 1 || threads[0].ID != Root || threads[0].Status != Idle {
		t.Fatalf("threads = %+v, %v", threads, err)
	}
	if reopened, err := Open(root, fxSnapshot); err != nil || reopened.Dir() != store.Dir() {
		t.Fatalf("Open after import: %v", err)
	}
	if list := List(root, 0); len(list) != 1 || list[0].ID != fxSnapshot || list[0].TypeScript {
		t.Fatalf("List = %+v", list)
	}
}

func TestImportSnapshotPlusStepJournal(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxJournal)
	_, meta, messages := mustImport(t, root, fxJournal)

	// Title and time are the last journal line's, as the TypeScript loader takes them.
	if meta.Title != "Fix the word counter (tested)" || !meta.UpdatedAt.Equal(time.UnixMilli(1792505190000)) || meta.Mode != "build" {
		t.Fatalf("meta = %+v", meta)
	}
	wantSpoken(t, messages,
		line{"user", "Fix the word counter — it miscounts “naïve café” ☕"},
		line{"assistant", "I'll read the file first."},
		line{"assistant", "The split is on single spaces; I will use a Unicode-aware pattern."},
		line{"user", "Now add a test."},
		line{"assistant", "The test is written."},
		// An internal nudge between two assistant messages stays: without it they would be adjacent.
		line{"user", "You have not run the test. Run it before finishing."},
		// The internal "interrupted" note after the last results is dropped.
	)
	last := messages[len(messages)-1]
	if last.Role != fantasy.MessageRoleTool || last.Content[0].(fantasy.ToolResultPart).ToolCallID != "call-4" {
		t.Fatalf("last message = %#v", last)
	}
	write := messages[5].Content[0].(fantasy.ToolCallPart)
	if write.ToolCallID != "call-3" || write.Input != `{"path":"test/wordcount.test.js","content":"test('counts', () => {});\n"}` {
		t.Fatalf("journal call = %#v", write)
	}
}

func TestImportRecordAfterCompaction(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxCompacted)
	_, meta, messages := mustImport(t, root, fxCompacted)
	if meta.Mode != "plan" {
		t.Fatalf("mode = %q", meta.Mode)
	}
	said := spoken(messages)
	if len(said) < 3 || said[0].role != "user" || !strings.HasPrefix(said[0].text, "[Standing constraints — still in force, not a summary]\nPermission mode: auto.") {
		t.Fatalf("first = %+v", said)
	}
	if said[1].role != "user" || said[1].text != "[Earlier conversation, summarized]\n\nAsked to fix the word counter; read src/wordcount.js; steps 0-4 done." {
		t.Fatalf("summary = %+v", said[1])
	}
	if end := said[len(said)-1]; end != (line{"assistant", "Step 5 done."}) {
		t.Fatalf("tail = %+v", end)
	}
	calls := 0
	for _, m := range messages {
		for _, part := range m.Content {
			if _, ok := part.(fantasy.ToolCallPart); ok {
				calls++
			}
		}
	}
	if calls == 0 {
		t.Fatal("the kept tail lost its tool calls")
	}
}

func TestImportRecordWithImages(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxImages)
	_, meta, messages := mustImport(t, root, fxImages)
	if meta.Mode != "defender" {
		t.Fatalf("mode = %q", meta.Mode)
	}
	wantSpoken(t, messages,
		line{"user", "What is wrong in @shots/error.png ?\n\n[image attached: shots/error.png]"},
		line{"assistant", "Looking."},
		line{"assistant", "The stack trace shows a null title."})
	viewed := messages[2].Content[0].(fantasy.ToolResultPart).Output.(fantasy.ToolResultOutputContentText)
	if viewed.Text != "shots/detail.png (image/png)\n\n[image viewed, not kept: shots/detail.png]" {
		t.Fatalf("viewed = %q", viewed.Text)
	}
}

func TestImportReplacesImageBytesStillInTheRecord(t *testing.T) {
	// A record that still carries image bytes (not passed through withoutImageData) gets the same
	// one-line notes; the bytes never reach the Go store.
	root := tsProject(t)
	id := "20261101T000000Z-imgraw"
	image := func(path string) []any {
		return []any{map[string]any{"path": path, "mediaType": "image/png", "data": "QkFTRTY0QllURVM="}}
	}
	user := tsUser("see")
	user["images"] = append(image("a.png"), image("b.png")...)
	result := tsResult("c1", "a.png (image/png)")
	result["images"] = image("a.png")
	writeTSRecord(t, root, id, tsMessages{user, tsCalls("", "c1"), result, tsAssistant("done")}, 1_800_000_000_000, nil)
	store, _, messages := mustImport(t, root, id)
	wantSpoken(t, messages, line{"user", "see\n\n[image attached: a.png; image attached: b.png]"}, line{"assistant", "done"})
	if text := messages[2].Content[0].(fantasy.ToolResultPart).Output.(fantasy.ToolResultOutputContentText).Text; text != "a.png (image/png)\n\n[image viewed, not kept: a.png]" {
		t.Fatalf("result = %q", text)
	}
	for name, data := range treeBytes(t, store.Dir()) {
		if strings.Contains(data, "QkFTRTY0QllURVM") {
			t.Fatalf("%s holds image bytes", name)
		}
	}
}

func TestImportMissingID(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxSnapshot)
	_, err := ImportTypeScript(root, "20200101T000000Z-absent")
	if err == nil || !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "20200101T000000Z-absent") {
		t.Fatalf("err = %v", err)
	}
	if _, err := ImportTypeScript(root, "../../etc/passwd"); err == nil || !strings.Contains(err.Error(), "bad session id") {
		t.Fatalf("unsafe id: err = %v", err)
	}
	nothingImported(t, root)
}

func TestImportCorruptFileIsAClearErrorAndLeavesNothing(t *testing.T) {
	good, err := os.ReadFile(filepath.Join("testdata", "ts-sessions", fxSnapshot+".json"))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(root string) []byte{
		"cut short": func(string) []byte { return good[:len(good)/2] },
		"not JSON":  func(string) []byte { return []byte("\x00\x01 not a session") },
		"empty":     func(string) []byte { return nil },
		"an array":  func(string) []byte { return []byte(`[]`) },
		"another session": func(root string) []byte {
			return bytes.Replace(withRoot(good, root), []byte(fxSnapshot), []byte("20261020T140010Z-other1"), 1)
		},
		"another project": func(string) []byte { return withRoot(good, "/somewhere/else") },
		"no messages": func(root string) []byte {
			return bytes.Replace(withRoot(good, root), []byte(`"messages":[`), []byte(`"massages":[`), 1)
		},
		"no approvals": func(root string) []byte {
			return bytes.Replace(withRoot(good, root), []byte(`"approvals":{`), []byte(`"approved":{`), 1)
		},
		"a newer schema": func(root string) []byte {
			return bytes.Replace(withRoot(good, root), []byte(`"schemaVersion":2`), []byte(`"schemaVersion":3`), 1)
		},
		"a negative balance": func(root string) []byte {
			return bytes.Replace(withRoot(good, root), []byte(`"totalRwf":12`), []byte(`"totalRwf":-1`), 1)
		},
	}
	for name, make := range cases {
		t.Run(name, func(t *testing.T) {
			root := tsProject(t)
			data := make(root)
			writeTSFile(t, root, fxSnapshot+".json", data)
			_, err := ImportTypeScript(root, fxSnapshot)
			if err == nil || !errors.Is(err, ErrTypeScriptSession) || !strings.Contains(err.Error(), fxSnapshot) {
				t.Fatalf("err = %v", err)
			}
			if errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a corrupt file reads as a missing one: %v", err)
			}
			nothingImported(t, root)
			if after, _ := os.ReadFile(filepath.Join(TypeScriptDirectory(root), fxSnapshot+".json")); !bytes.Equal(after, data) {
				t.Fatal("the corrupt file was changed")
			}
			if _, err := OpenAny(root, fxSnapshot); err == nil {
				t.Fatal("OpenAny opened a corrupt session")
			}
			if list := ListTypeScript(root, 0); len(list) != 0 {
				t.Fatalf("a corrupt session is listed: %+v", list)
			}
		})
	}
}

func withRoot(fixture []byte, root string) []byte {
	quoted, _ := json.Marshal(root)
	return bytes.ReplaceAll(fixture, []byte(`"{root}"`), quoted)
}

func TestAFailedImportLeavesNothingHalfMade(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxSnapshot)
	// Something that is not a session already sits where the session must go: the rename fails.
	final := filepath.Join(Directory(root), fxSnapshot)
	if err := os.MkdirAll(final, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(final, "stray"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportTypeScript(root, fxSnapshot); err == nil {
		t.Fatal("import over a non-session directory succeeded")
	}
	entries, _ := os.ReadDir(Directory(root))
	if len(entries) != 1 || entries[0].Name() != fxSnapshot {
		t.Fatalf("left behind: %v", entries)
	}
	if got := treeBytes(t, final); len(got) != 1 || got["stray"] != "x" {
		t.Fatalf("the directory in the way was changed: %v", got)
	}
	// Out of the way, the same import works.
	if err := os.RemoveAll(final); err != nil {
		t.Fatal(err)
	}
	mustImport(t, root, fxSnapshot)
}

func TestImportOpensAnExistingGoSessionInsteadOfReplacingIt(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxSnapshot)
	store, meta, _ := mustImport(t, root, fxSnapshot)
	// The Go engine goes on with it.
	meta.Title = "continued in Go"
	if err := store.SaveMeta(meta); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMessages(Root, []fantasy.Message{user("only this")}); err != nil {
		t.Fatal(err)
	}
	_, again, messages := mustImport(t, root, fxSnapshot)
	if again.Title != "continued in Go" || len(messages) != 1 {
		t.Fatalf("a second import replaced the Go session: %+v, %d messages", again, len(messages))
	}
}

func TestIsTypeScriptSession(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxSnapshot)
	if !IsTypeScriptSession(root, fxSnapshot) {
		t.Fatal("a TypeScript session is not seen")
	}
	for _, id := range []string{"", "latest", "20200101T000000Z-absent", "../sessions/" + fxSnapshot, fxSnapshot + ".json"} {
		if IsTypeScriptSession(root, id) {
			t.Fatalf("IsTypeScriptSession(%q) = true", id)
		}
	}
	mustImport(t, root, fxSnapshot)
	if !IsTypeScriptSession(root, fxSnapshot) {
		t.Fatal("the original is still there after the import, and still a TypeScript session")
	}
	goOnly, goRoot := newStore(t)
	if IsTypeScriptSession(goRoot, filepath.Base(goOnly.Dir())) {
		t.Fatal("a Go session is not a TypeScript one")
	}
}

func TestOpenAnyByID(t *testing.T) {
	root := tsProject(t)
	installFixture(t, root, fxJournal)
	goStore, err := Create(root, Meta{ID: "20261101T101010Z-gogogo", Cwd: root, Title: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenAny(root, "20261101T101010Z-gogogo"); err != nil || got.Dir() != goStore.Dir() {
		t.Fatalf("a Go session: %v", err)
	}
	if entries, _ := os.ReadDir(Directory(root)); len(entries) != 1 {
		t.Fatal("opening a Go session imported something")
	}
	got, err := OpenAny(root, fxJournal)
	if err != nil {
		t.Fatal(err)
	}
	if meta, _ := got.Meta(); meta.ID != fxJournal || meta.Title != "Fix the word counter (tested)" {
		t.Fatalf("meta = %+v", meta)
	}
	if _, err := OpenAny(root, "20200101T000000Z-absent"); err == nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: err = %v", err)
	}
}

func TestOpenAnyLatestAcrossBothStores(t *testing.T) {
	root := tsProject(t)
	if _, err := OpenAny(root, "latest"); err == nil {
		t.Fatal("latest in an empty project opened something")
	}
	const older, newer = "20261101T000000Z-older1", "20261102T000000Z-newer1"
	writeTSRecord(t, root, older, tsMessages{tsUser("old")}, time.Now().Add(-48*time.Hour).UnixMilli(), map[string]any{"title": "older"})
	writeTSRecord(t, root, newer, tsMessages{tsUser("new")}, time.Now().Add(time.Hour).UnixMilli(), map[string]any{"title": "newer"})
	writeTSFile(t, root, "20261103T000000Z-broken.json", []byte(`{"id":`)) // newest by name, unreadable: never latest

	// A Go session saved now is newer than the first TypeScript one and older than the second.
	goStore, err := Create(root, Meta{ID: "20261101T101010Z-gogogo", Cwd: root, Title: "go"})
	if err != nil {
		t.Fatal(err)
	}
	latest, err := OpenAny(root, "latest")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(latest.Dir()) != newer {
		t.Fatalf("latest = %s, want the newer TypeScript session", filepath.Base(latest.Dir()))
	}
	if meta, _ := latest.Meta(); meta.Title != "newer" {
		t.Fatalf("imported meta = %+v", meta)
	}
	if _, err := os.Stat(filepath.Join(Directory(root), older)); err == nil {
		t.Fatal("latest imported a session it did not open")
	}
	// Open's own "latest" is unchanged: Go sessions only, by their own times.
	if _, err := Open(root, "latest"); err != nil {
		t.Fatal(err)
	}

	// The Go session is used again: now it is the newest of both stores.
	time.Sleep(5 * time.Millisecond)
	os.RemoveAll(filepath.Join(Directory(root), newer))
	os.Remove(filepath.Join(TypeScriptDirectory(root), newer+".json"))
	meta, _ := goStore.Meta()
	if err := goStore.SaveMeta(meta); err != nil {
		t.Fatal(err)
	}
	latest, err = OpenAny(root, "latest")
	if err != nil || latest.Dir() != goStore.Dir() {
		t.Fatalf("latest = %v, %v, want the Go session", latest, err)
	}
	if _, err := os.Stat(filepath.Join(Directory(root), older)); err == nil {
		t.Fatal("choosing a Go session imported a TypeScript one")
	}
}

func TestListTypeScriptAndListAny(t *testing.T) {
	root := tsProject(t)
	if list := ListTypeScript(root, 0); len(list) != 0 {
		t.Fatalf("empty project: %+v", list)
	}
	installFixture(t, root, fxSnapshot)  // updated 1796238385901
	installFixture(t, root, fxJournal)   // updated 1792505190000, through its journal
	installFixture(t, root, fxCompacted) // updated 1796238386051
	writeTSFile(t, root, "20261103T000000Z-broken.json", []byte(`{"id":`))
	writeTSFile(t, root, fxImages+".lease", []byte("123\n"))
	writeTSRecord(t, root, "not-a-go-id", tsMessages{tsUser("x")}, 1_900_000_000_000, nil)

	list := ListTypeScript(root, 0)
	if len(list) != 3 || list[0].ID != fxCompacted || list[1].ID != fxSnapshot || list[2].ID != fxJournal {
		t.Fatalf("list = %+v", list)
	}
	for _, s := range list {
		if !s.TypeScript {
			t.Fatalf("%s is not marked as a TypeScript session", s.ID)
		}
	}
	if list[2].Title != "Fix the word counter (tested)" || !list[2].UpdatedAt.Equal(time.UnixMilli(1792505190000)) {
		t.Fatalf("the journal's title and time are not the listed ones: %+v", list[2])
	}
	if short := ListTypeScript(root, 2); len(short) != 2 || short[0].ID != fxCompacted {
		t.Fatalf("limit: %+v", short)
	}
	if got := List(root, 0); len(got) != 0 {
		t.Fatalf("List shows TypeScript sessions: %+v", got)
	}

	// Once imported, a session is a Go session: listed by List, no longer by ListTypeScript.
	mustImport(t, root, fxSnapshot)
	list = ListTypeScript(root, 0)
	if len(list) != 2 || list[0].ID != fxCompacted || list[1].ID != fxJournal {
		t.Fatalf("after import: %+v", list)
	}
	goList := List(root, 0)
	if len(goList) != 1 || goList[0].ID != fxSnapshot || goList[0].TypeScript {
		t.Fatalf("List = %+v", goList)
	}
	all := ListAny(root, 0)
	if len(all) != 3 || all[0].ID != fxCompacted || all[1].ID != fxSnapshot || all[2].ID != fxJournal {
		t.Fatalf("ListAny = %+v", all)
	}
	if !all[0].TypeScript || all[1].TypeScript || !all[2].TypeScript {
		t.Fatalf("ListAny origins = %+v", all)
	}
	if two := ListAny(root, 2); len(two) != 2 {
		t.Fatalf("ListAny limit = %+v", two)
	}
}

func TestJournalLinesThatDoNotExtendTheSnapshotAreIgnored(t *testing.T) {
	const at = int64(1_800_000_000_000)
	snapshot := tsMessages{tsUser("one"), tsAssistant("two")}
	entry := func(base, seq, from int, text string) []byte {
		return journalEntry(t, journalLine{Base: base, Seq: seq, From: from, Append: []any{tsUser(text)}, Title: "t" + text, UpdatedAt: at + int64(seq)})
	}
	cases := map[string]struct {
		journal []byte
		want    []string
		title   string
	}{
		"applied in order":            {join(entry(1, 1, 2, "a"), entry(1, 2, 3, "b")), []string{"one", "two", "a", "b"}, "tb"},
		"older base first is skipped": {join(entry(0, 1, 2, "stale"), entry(0, 2, 3, "stale2"), entry(1, 1, 2, "a")), []string{"one", "two", "a"}, "ta"},
		"older base later ends it":    {join(entry(1, 1, 2, "a"), entry(0, 2, 3, "stale"), entry(1, 2, 3, "b")), []string{"one", "two", "a"}, "ta"},
		"a newer base ends it":        {join(entry(2, 1, 2, "future"), entry(1, 1, 2, "a")), []string{"one", "two"}, "generated"},
		"out of sequence ends it":     {join(entry(1, 1, 2, "a"), entry(1, 3, 3, "c")), []string{"one", "two", "a"}, "ta"},
		"a torn last line":            {join(entry(1, 1, 2, "a"), bytes.TrimSuffix(entry(1, 2, 3, "b"), []byte("\n"))), []string{"one", "two", "a"}, "ta"},
		"a half-written last line":    {join(entry(1, 1, 2, "a"), entry(1, 2, 3, "b")[:40]), []string{"one", "two", "a"}, "ta"},
		"a bad hash ends it":          {join(entry(1, 1, 2, "a"), bytes.Replace(entry(1, 2, 3, "b"), []byte(`"content":"b"`), []byte(`"content":"B"`), 1), entry(1, 3, 4, "c")), []string{"one", "two", "a"}, "ta"},
		"garbage ends it":             {join(entry(1, 1, 2, "a"), []byte("not json\n"), entry(1, 2, 3, "b")), []string{"one", "two", "a"}, "ta"},
		"a gap ends it":               {join(entry(1, 1, 5, "far")), []string{"one", "two"}, "generated"},
		"a step may rewrite the tail": {join(entry(1, 1, 1, "instead")), []string{"one", "instead"}, "tinstead"},
		"an empty journal":            {nil, []string{"one", "two"}, "generated"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := tsProject(t)
			id := "20261101T000000Z-journl"
			writeTSRecord(t, root, id, snapshot, at, nil)
			writeTSFile(t, root, id+".steps.jsonl", c.journal)
			before := treeBytes(t, TypeScriptDirectory(root))
			_, meta, messages := mustImport(t, root, id)
			var got []string
			for _, l := range spoken(messages) {
				got = append(got, l.text)
			}
			if !reflect.DeepEqual(got, c.want) || meta.Title != c.title {
				t.Fatalf("got %q titled %q, want %q titled %q", got, meta.Title, c.want, c.title)
			}
			if !reflect.DeepEqual(before, treeBytes(t, TypeScriptDirectory(root))) {
				t.Fatal("the journal was changed (a torn line must be left for its owner)")
			}
		})
	}
}

func join(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func TestInternalMessagesAreKeptOnlyWhereDroppingThemWouldPutTwoOfARoleTogether(t *testing.T) {
	cases := map[string]struct {
		source tsMessages
		want   []line
	}{
		"a nudge after results goes": {
			tsMessages{tsUser("q"), tsCalls("", "c1"), tsResult("c1", "r"), tsInternal(tsUser("nudge")), tsAssistant("a")},
			[]line{{"user", "q"}, {"assistant", "a"}},
		},
		"a nudge between two assistant messages stays": {
			tsMessages{tsUser("q"), tsAssistant("done"), tsInternal(tsUser("nudge")), tsAssistant("really done")},
			[]line{{"user", "q"}, {"assistant", "done"}, {"user", "nudge"}, {"assistant", "really done"}},
		},
		"of two nudges between assistant messages one stays": {
			tsMessages{tsUser("q"), tsAssistant("done"), tsInternal(tsUser("n1")), tsInternal(tsUser("n2")), tsAssistant("really done")},
			[]line{{"user", "q"}, {"assistant", "done"}, {"user", "n1"}, {"assistant", "really done"}},
		},
		"a nudge next to a real request goes": {
			tsMessages{tsUser("q"), tsAssistant("a"), tsInternal(tsUser("set aside")), tsUser("next"), tsAssistant("b")},
			[]line{{"user", "q"}, {"assistant", "a"}, {"user", "next"}, {"assistant", "b"}},
		},
		"the set-aside marker before the request goes": {
			tsMessages{map[string]any{"role": "system", "content": "sys"}, tsInternal(tsUser("[set aside]")), tsUser("q"), tsAssistant("a")},
			[]line{{"user", "q"}, {"assistant", "a"}},
		},
		"a nudge that opens the conversation before an assistant stays": {
			tsMessages{tsInternal(tsUser("recovered")), tsAssistant("a")},
			[]line{{"user", "recovered"}, {"assistant", "a"}},
		},
		"the interrupted note after results goes": {
			tsMessages{tsUser("q"), tsCalls("", "c1"), tsResult("c1", "r"), tsInternal(tsAssistant("interrupted")), tsUser("again")},
			[]line{{"user", "q"}, {"user", "again"}},
		},
		"an internal assistant note between two requests stays": {
			tsMessages{tsUser("q"), tsInternal(tsAssistant("interrupted")), tsUser("again")},
			[]line{{"user", "q"}, {"assistant", "interrupted"}, {"user", "again"}},
		},
		"an internal assistant note after an answered request goes": {
			tsMessages{tsUser("q"), tsAssistant("a"), tsInternal(tsAssistant("note"))},
			[]line{{"user", "q"}, {"assistant", "a"}},
		},
		"an internal message that carries answered calls stays whole": {
			tsMessages{tsUser("q"), tsInternal(tsCalls("checking", "c1")), tsResult("c1", "r"), tsAssistant("a")},
			[]line{{"user", "q"}, {"assistant", "checking"}, {"assistant", "a"}},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := tsProject(t)
			id := "20261101T000000Z-intern"
			writeTSRecord(t, root, id, c.source, 1_800_000_000_000, nil)
			_, _, messages := mustImport(t, root, id)
			wantSpoken(t, messages, c.want...)
		})
	}
}

func TestImportRepairsHalfPairs(t *testing.T) {
	root := tsProject(t)
	id := "20261101T000000Z-pairs1"
	source := tsMessages{
		tsResult("ghost", "a result before any call"),
		tsUser("q"),
		tsCalls("two calls, one answered", "c1", "c2"),
		tsResult("c1", "first"),
		tsResult("c1", "a second answer to the same call"),
		tsResult("zz", "an answer to nothing"),
		tsUser("next"),
		tsResult("c2", "too late: not after its call"),
		tsCalls("", "c1"), // the id again
		tsResult("c1", "for the duplicate"),
		tsCalls("", "c3"), // never answered, and no text: nothing left of it
		tsAssistant("end"),
	}
	writeTSRecord(t, root, id, source, 1_800_000_000_000, nil)
	_, _, messages := mustImport(t, root, id)
	wantSpoken(t, messages, line{"user", "q"}, line{"assistant", "two calls, one answered"}, line{"user", "next"}, line{"assistant", "end"})
	if len(messages) != 5 {
		t.Fatalf("messages = %d", len(messages))
	}
	if call := messages[1].Content[1].(fantasy.ToolCallPart); len(messages[1].Content) != 2 || call.ToolCallID != "c1" {
		t.Fatalf("assistant = %#v", messages[1].Content)
	}
	result := messages[2].Content[0].(fantasy.ToolResultPart)
	if len(messages[2].Content) != 1 || result.Output.(fantasy.ToolResultOutputContentText).Text != "first" {
		t.Fatalf("results = %#v", messages[2].Content)
	}
}

func TestImportArgumentsAndModes(t *testing.T) {
	root := tsProject(t)
	id := "20261101T000000Z-args01"
	call := func(id string, arguments any, withArguments bool) map[string]any {
		c := map[string]any{"id": id, "name": "t"}
		if withArguments {
			c["arguments"] = arguments
		}
		return c
	}
	source := tsMessages{
		tsUser("q"),
		map[string]any{"role": "assistant", "content": "", "toolCalls": []any{
			call("object", map[string]any{"b": 1, "a": []any{1.5, "<x>", nil}}, true),
			call("null", nil, true),
			call("absent", nil, false),
			call("text", `{"path":"a"}`, true), // arguments left as the model's own JSON text
			call("prose", "not json", true),
			call("list", []any{1}, true),
			call("number", 3, true),
			map[string]any{"id": "", "name": "t", "arguments": map[string]any{}},
			map[string]any{"id": "noname", "arguments": map[string]any{}},
			"not a call",
		}},
		tsResult("object", "1"), tsResult("null", "2"), tsResult("absent", "3"), tsResult("text", "4"),
		tsResult("prose", "5"), tsResult("list", "6"), tsResult("number", "7"), tsResult("", "8"), tsResult("noname", "9"),
	}
	writeTSRecord(t, root, id, source, 1_800_000_000_000, map[string]any{"mode": "yolo", "modelSelection": "claude"})
	_, meta, messages := mustImport(t, root, id)
	got := map[string]string{}
	for _, part := range messages[1].Content {
		c := part.(fantasy.ToolCallPart)
		got[c.ToolCallID] = c.Input
	}
	// encoding/json writes map keys sorted, so the source bytes were {"a":…,"b":…}.
	want := map[string]string{"object": `{"a":[1.5,"<x>",null],"b":1}`, "null": `{}`, "absent": `{}`, "text": `{"path":"a"}`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inputs = %v", got)
	}
	if len(messages[2].Content) != 4 {
		t.Fatalf("results = %d", len(messages[2].Content))
	}
	if meta.Mode != "" || meta.Provider != "" || meta.Model != "" {
		t.Fatalf("an unknown mode or model selection was carried: %+v", meta)
	}
}

// The calls in packages/core/src/cli/fixtures/failing-calls.json are ones a model really sent.
// Their arguments must reach the Go store as the same JSON, byte for byte.
func TestImportKeepsRealToolCallArgumentsExactly(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "failing-calls.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Calls []struct {
			Tool string          `json:"tool"`
			Args json.RawMessage `json:"args"`
		} `json:"calls"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil || len(fixture.Calls) == 0 {
		t.Fatalf("fixture: %d calls, %v", len(fixture.Calls), err)
	}
	messages := tsMessages{tsUser("go")}
	for i, c := range fixture.Calls {
		id := fmt.Sprintf("real-%d", i)
		messages = append(messages,
			map[string]any{"role": "assistant", "content": "", "toolCalls": []any{map[string]any{"id": id, "name": c.Tool, "arguments": c.Args}}},
			map[string]any{"role": "tool", "toolCallId": id, "name": c.Tool, "content": "ok"})
	}
	root := tsProject(t)
	id := "20261101T000000Z-real01"
	writeTSRecord(t, root, id, messages, 1_800_000_000_000, nil)
	_, _, imported := mustImport(t, root, id)
	if len(imported) != 1+2*len(fixture.Calls) {
		t.Fatalf("messages = %d, want %d", len(imported), 1+2*len(fixture.Calls))
	}
	for i, c := range fixture.Calls {
		var want bytes.Buffer
		if err := json.Compact(&want, c.Args); err != nil {
			t.Fatal(err)
		}
		call := imported[1+2*i].Content[0].(fantasy.ToolCallPart)
		if call.ToolName != c.Tool || call.Input != want.String() {
			t.Fatalf("call %d = %s %s, want %s %s", i, call.ToolName, call.Input, c.Tool, want.String())
		}
	}
}

// ---- invariants over generated records ----

type generator struct {
	r    *rand.Rand
	next int
	used []string
}

func (g *generator) pick(n int) int { return g.r.IntN(n) }

func (g *generator) callID() string {
	g.next++
	id := fmt.Sprintf("call-%d", g.next)
	g.used = append(g.used, id)
	return id
}

func (g *generator) text() string {
	switch g.pick(14) {
	case 0:
		return ""
	case 1:
		return " \n\t "
	case 2:
		return "naïve café ☕ 日本語 🧑🏽‍💻 ‮RTL‬ <script>&amp;</script>"
	case 3:
		if g.pick(8) == 0 {
			return strings.Repeat("large ünïcode ", 2000+g.pick(60000)) // up to about 1 MB
		}
		return strings.Repeat("long ünïcode ", 100+g.pick(400))
	case 4:
		return "What is in @shot.png ?\n\n[image attached: shot.png]"
	case 5:
		return "  leading and trailing space kept  \n"
	case 6:
		return "quotes \" and \\ backslashes \\n and a tab\t and a NUL-like \u0001 control"
	default:
		return fmt.Sprintf("message %d", g.r.Int64())
	}
}

func (g *generator) arguments() (any, bool) {
	switch g.pick(10) {
	case 0:
		return nil, true
	case 1:
		return nil, false
	case 2:
		return "free text", true
	case 3:
		return []any{1, 2}, true
	case 4:
		return `{"path":"from a string"}`, true
	default:
		return map[string]any{"path": g.text(), "n": g.pick(1000), "deep": map[string]any{"k": []any{true, nil, 1.25}}}, true
	}
}

func (g *generator) call(id string) any {
	c := map[string]any{"id": id, "name": []string{"read_file", "run_command", "edit_file"}[g.pick(3)]}
	if arguments, ok := g.arguments(); ok {
		c["arguments"] = arguments
	}
	switch g.pick(25) {
	case 0:
		delete(c, "name")
	case 1:
		c["id"] = ""
	case 2:
		c["id"] = 7
	case 3:
		return "a call that is not an object"
	}
	return c
}

func (g *generator) internal(m map[string]any) map[string]any {
	content, _ := m["content"].(string)
	m["content"] = "[internal] " + content
	m["internal"] = true
	return m
}

func (g *generator) images(m map[string]any) map[string]any {
	m["images"] = []any{map[string]any{"path": "shots/a.png", "mediaType": "image/png", "data": "QkFTRTY0"}}
	return m
}

// step is the next few messages of a generated transcript: well-formed exchanges mixed with every
// malformed shape the importer must survive.
func (g *generator) step() []any {
	switch g.pick(22) {
	case 0, 1, 2:
		return []any{tsUser(g.text())}
	case 3, 4:
		return []any{tsAssistant(g.text())}
	case 5, 6, 7, 8: // a complete exchange, results in any order
		n := 1 + g.pick(4)
		var calls, out []any
		for i := 0; i < n; i++ {
			id := g.callID()
			calls = append(calls, g.call(id))
			out = append(out, tsResult(id, g.text()))
		}
		g.r.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		return append([]any{map[string]any{"role": "assistant", "content": g.text(), "toolCalls": calls}}, out...)
	case 9: // calls with some or all results missing
		a, b := g.callID(), g.callID()
		out := []any{map[string]any{"role": "assistant", "content": g.text(), "toolCalls": []any{g.call(a), g.call(b)}}}
		if g.pick(2) == 0 {
			out = append(out, tsResult(b, g.text()))
		}
		return out
	case 10: // a result nobody asked for
		return []any{tsResult(fmt.Sprintf("orphan-%d", g.pick(5)), g.text())}
	case 11: // a call id used before, answered again
		if len(g.used) == 0 {
			return []any{tsUser(g.text())}
		}
		id := g.used[g.pick(len(g.used))]
		return []any{map[string]any{"role": "assistant", "content": g.text(), "toolCalls": []any{g.call(id), g.call(id)}}, tsResult(id, g.text()), tsResult(id, g.text())}
	case 12: // a result separated from its call
		id := g.callID()
		return []any{map[string]any{"role": "assistant", "content": g.text(), "toolCalls": []any{g.call(id)}}, tsUser(g.text()), tsResult(id, g.text())}
	case 13:
		return []any{map[string]any{"role": "system", "content": g.text()}}
	case 14:
		return []any{g.internal(tsUser(g.text()))}
	case 15:
		return []any{g.internal(tsAssistant(g.text()))}
	case 16:
		return []any{g.images(tsUser(g.text()))}
	case 17: // an image a tool returned, still carrying its bytes
		id := g.callID()
		return []any{map[string]any{"role": "assistant", "content": g.text(), "toolCalls": []any{g.call(id)}}, g.images(tsResult(id, g.text()))}
	case 18: // shapes no writer should produce
		return []any{[]any{
			nil, "a string", 42, []any{}, map[string]any{},
			map[string]any{"role": "developer", "content": "x"},
			map[string]any{"role": "user", "content": 12},
			map[string]any{"role": "user"},
			map[string]any{"role": "assistant", "content": nil, "toolCalls": "none"},
			map[string]any{"role": "tool", "content": "x"},
			map[string]any{"role": 3, "content": "x"},
			map[string]any{"role": "user", "content": "kept despite odd extras", "internal": "yes", "images": "none", "toolCalls": 9},
		}[g.pick(12)]}
	case 19: // an internal message carrying calls
		id := g.callID()
		return []any{g.internal(map[string]any{"role": "assistant", "content": g.text(), "toolCalls": []any{g.call(id)}}), tsResult(id, g.text())}
	default:
		return []any{tsUser(g.text()), tsAssistant(g.text())}
	}
}

// expected is what must survive: every user and assistant message of the source that is not internal
// and has text, in order, with its text exactly (and the note that stands for its images).
func expected(source []any) []line {
	var out []line
	for _, raw := range source {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		content, isText := m["content"].(string)
		if (role != "user" && role != "assistant") || !isText || m["internal"] == true {
			continue
		}
		if images, ok := m["images"].([]any); ok && len(images) > 0 {
			content += "\n\n[image attached: shots/a.png]"
		}
		if strings.TrimSpace(content) == "" {
			continue
		}
		out = append(out, line{role, content})
	}
	return out
}

func TestImportInvariantsOverGeneratedRecords(t *testing.T) {
	rounds := 200
	if testing.Short() {
		rounds = 60
	}
	root := tsProject(t)
	for round := 0; round < rounds; round++ {
		seed := uint64(round) + 1
		g := &generator{r: rand.New(rand.NewPCG(seed, 0x5eed))}
		id := fmt.Sprintf("20261101T%06dZ-gen%03d", round%240000, round%1000)
		const at = int64(1_800_000_000_000)

		// The snapshot, then journal lines that extend it, as the TypeScript writer leaves them.
		var source []any
		for i, n := 0, g.pick(12); i < n; i++ {
			source = append(source, g.step()...)
		}
		snapshot := append([]any{}, source...)
		if snapshot == nil {
			snapshot = []any{}
		}
		revision := 1 + g.pick(5)
		var journal []byte
		if g.pick(4) == 0 { // lines of an older revision a failed cleanup left behind
			journal = append(journal, journalEntry(t, journalLine{Base: revision - 1, Seq: 1, From: 0, Append: []any{tsUser("stale")}, Title: "stale", UpdatedAt: 1})...)
		}
		title, updatedAt := "generated", at
		seq := 0
		for i, n := 0, g.pick(4); i < n; i++ {
			from := len(source)
			if g.pick(8) == 0 && from > 0 {
				from = g.pick(from + 1) // a step that rewrote the tail
			}
			var added []any
			for j, m := 0, g.pick(4); j < m; j++ {
				added = append(added, g.step()...)
			}
			seq++
			title, updatedAt = fmt.Sprintf("generated, step %d", seq), at+int64(seq)*1000
			journal = append(journal, journalEntry(t, journalLine{Base: revision, Seq: seq, From: from, Append: added, Title: title, UpdatedAt: updatedAt})...)
			source = append(append([]any{}, source[:from]...), added...)
		}
		switch g.pick(5) { // what a crash leaves at the end; none of it may be read
		case 0:
			torn := journalEntry(t, journalLine{Base: revision, Seq: seq + 1, From: len(source), Append: []any{tsUser("torn")}, Title: "torn", UpdatedAt: at * 2})
			journal = append(journal, torn[:1+g.pick(len(torn)-1)]...)
		case 1:
			journal = append(journal, []byte("{\"base\":"+fmt.Sprint(revision)+",\"seq\":\n")...)
			journal = append(journal, journalEntry(t, journalLine{Base: revision, Seq: seq + 1, From: len(source), Append: []any{tsUser("after garbage")}, Title: "after", UpdatedAt: at * 2})...)
		case 2:
			journal = append(journal, journalEntry(t, journalLine{Base: revision, Seq: seq + 2, From: len(source), Append: []any{tsUser("skipped a number")}, Title: "gap", UpdatedAt: at * 2})...)
		}
		writeTSRecord(t, root, id, snapshot, at, map[string]any{"revision": revision, "mode": []string{"plan", "build", "auto", "defender"}[g.pick(4)]})
		if journal != nil {
			writeTSFile(t, root, id+".steps.jsonl", journal)
		}
		sourceFiles := treeBytes(t, TypeScriptDirectory(root))

		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("seed %d (%s): %s", seed, id, fmt.Sprintf(format, args...))
		}
		store, err := ImportTypeScript(root, id)
		if err != nil {
			fail("import: %v", err)
		}
		messages, err := store.Messages(Root)
		if err != nil {
			fail("messages: %v", err)
		}
		if err := checkValid(messages); err != nil {
			fail("not valid: %v", err)
		}
		// Internal messages that had to stay are the only additions; everything else is the source's.
		var said []line
		for _, l := range spoken(messages) {
			if !strings.HasPrefix(l.text, "[internal] ") {
				said = append(said, l)
			}
		}
		if want := expected(source); !reflect.DeepEqual(said, want) {
			fail("spoken: %d lines, want %d\n got %.300q\nwant %.300q", len(said), len(want), said, want)
		}
		meta, err := store.Meta()
		if err != nil || meta.ID != id || meta.Title != title || !meta.UpdatedAt.Equal(time.UnixMilli(updatedAt)) || meta.Cwd != root {
			fail("meta = %+v, %v (want title %q)", meta, err, title)
		}
		for name, data := range treeBytes(t, store.Dir()) {
			if strings.Contains(data, "QkFTRTY0") {
				fail("%s holds image bytes", name)
			}
			if strings.HasPrefix(name, ".") {
				fail("a temporary file is left: %s", name)
			}
		}

		// Idempotent: a second import changes nothing, and an import from scratch writes the same bytes.
		first := treeBytes(t, store.Dir())
		if _, err := ImportTypeScript(root, id); err != nil {
			fail("second import: %v", err)
		}
		if !reflect.DeepEqual(first, treeBytes(t, store.Dir())) {
			fail("a second import changed the Go session")
		}
		if err := os.RemoveAll(store.Dir()); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenAny(root, id); err != nil {
			fail("import again from scratch: %v", err)
		}
		if !reflect.DeepEqual(first, treeBytes(t, store.Dir())) {
			fail("importing the same record twice wrote different bytes")
		}
		if entries, _ := os.ReadDir(Directory(root)); len(entries) != 1 {
			fail("the store holds %d entries, want only the session", len(entries))
		}
		if !reflect.DeepEqual(sourceFiles, treeBytes(t, TypeScriptDirectory(root))) {
			fail("the TypeScript files were changed")
		}
		// Keep the project small: one session at a time.
		os.RemoveAll(store.Dir())
		os.RemoveAll(TypeScriptDirectory(root))
	}
}

// The developer's own sessions, when pointed at them (nothing is written anywhere):
//
//	FRIDAY_TS_SESSIONS_ROOT=/path/to/project go test ./internal/core/thread -run RealSessions -v
func TestConvertRealSessionsReadOnly(t *testing.T) {
	root := os.Getenv("FRIDAY_TS_SESSIONS_ROOT")
	if root == "" {
		t.Skip("set FRIDAY_TS_SESSIONS_ROOT to a project with .archymedes/sessions")
	}
	entries, err := os.ReadDir(TypeScriptDirectory(root))
	if err != nil {
		t.Fatal(err)
	}
	read, withJournal, total := 0, 0, 0
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		record, err := readTypeScript(root, id)
		if err != nil {
			t.Logf("%s: %v", id, err)
			continue
		}
		read++
		if record.journalApplied > 0 {
			withJournal++
		}
		messages, _ := convertTypeScript(record.messages)
		total += len(messages)
		if err := checkValid(messages); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
	t.Logf("%d sessions read (%d with journal steps applied), %d messages after conversion", read, withJournal, total)
}
