package thread

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"charm.land/fantasy"
)

// Sessions the TypeScript engine wrote, opened by the Go engine.
//
// The TypeScript engine keeps a session as <project>/.archymedes/sessions/<id>.json (a whole
// snapshot: packages/core/src/cli/session.ts) plus, between snapshots, <id>.steps.jsonl (one line
// per completed step). ImportTypeScript reads both exactly as that engine's loadSession does,
// converts the conversation to Fantasy messages, and writes it as a Go session with the same id
// under .archymedes/go-sessions/<id>/. The TypeScript files are only ever read.
//
// What converts, and what does not:
//
//   - System messages are dropped: the Go engine writes its own system prompt each run.
//   - Tool calls and results become pairs the store's own rule (Complete) accepts, held more
//     strictly: a call is kept only with exactly one result, found in the run of tool messages right
//     after its assistant message; a result is kept only for such a call. The TypeScript record
//     does not say whether a result was an error (that is only in its event journal), so every
//     result is imported as text; the error's words are still its content.
//   - Internal messages (nudges the engine wrote in the user's or assistant's name) are dropped,
//     unless dropping one would put two assistant messages, or two user messages, next to each
//     other, or leave the conversation opening with an assistant message.
//   - Images: a saved record holds a one-line note in place of each image, and the note is kept as
//     text. Image bytes still in a record are replaced by the same note; none reach the Go store.
//   - Standing approvals are carried as they are: both engines key them by the same versioned
//     action digest (policy.ApprovalPolicyVersion), and both read an unversioned key as a legacy
//     decision.
//   - The record's `integrity` checksum is not verified (it is over a JavaScript-specific canonical
//     form); its money total, routing receipts, recalled-memory keys and checkpoints have no place
//     in Meta and are left behind in the original.

// ErrTypeScriptSession marks a TypeScript session file that exists but cannot be imported: it is
// corrupt, belongs to another project, or was written by a newer Friday.
var ErrTypeScriptSession = errors.New("TypeScript session cannot be imported")

// TypeScriptDirectory is where a project's TypeScript-engine sessions live.
func TypeScriptDirectory(root string) string {
	return filepath.Join(root, ".archymedes", "sessions")
}

// tsSchemaVersion is the newest record this reads (SESSION_SCHEMA_VERSION in session.ts).
const tsSchemaVersion = 2

// IsTypeScriptSession reports whether the TypeScript engine has a session file with this id in the
// project. It says nothing about the Go store: an imported session is still a TypeScript session
// here, because the original is kept. Ids the Go store cannot hold are never TypeScript sessions.
func IsTypeScriptSession(root, id string) bool {
	if !idPattern.MatchString(id) {
		return false
	}
	info, err := os.Stat(filepath.Join(TypeScriptDirectory(root), id+".json"))
	return err == nil && info.Mode().IsRegular()
}

func goSessionExists(root, id string) bool {
	_, err := os.Stat(filepath.Join(Directory(root), id, "session.json"))
	return err == nil
}

// ImportTypeScript opens a TypeScript-engine session as a Go session with the same id, converting
// it first if the Go store does not have it yet. The TypeScript files are not changed.
//
// If the Go session already exists it is opened as it is, whatever the TypeScript file now says: an
// import happens once, and the Go engine's later turns are never overwritten. A failed import
// leaves nothing in the Go store: the session is built in a temporary directory beside its final
// place and renamed there whole.
//
// The error wraps fs.ErrNotExist when the project has no such TypeScript session, and
// ErrTypeScriptSession when its file cannot be used.
func ImportTypeScript(root, id string) (*Store, error) {
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("bad session id %q", id)
	}
	if goSessionExists(root, id) {
		return Open(root, id)
	}
	record, err := readTypeScript(root, id)
	if err != nil {
		return nil, err
	}
	messages, sources := convertTypeScript(record.messages)

	meta := Meta{
		ID: id, Title: record.title, Cwd: root,
		Provider: record.provider, Model: record.model, Mode: record.mode,
		Approvals:     record.approvals,
		ClaudeSession: record.claudeSession, CodexThread: record.codexThread,
		CreatedAt: record.createdAt, UpdatedAt: record.updatedAt,
	}
	for engine, seen := range record.engineSeen {
		if meta.EngineSeen == nil {
			meta.EngineSeen = map[string]int{}
		}
		meta.EngineSeen[engine] = seenAfterImport(sources, seen)
	}

	parent := Directory(root)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	removeStaleImports(parent, id)
	tmp, err := os.MkdirTemp(parent, ".import-"+id+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp) // nothing is left there once it has been renamed

	building := &Store{dir: tmp}
	// Not SaveMeta: the session keeps the time the TypeScript engine last wrote it.
	if err := building.writeJSON("session.json", meta); err != nil {
		return nil, err
	}
	if err := building.SaveMessages(Root, messages); err != nil {
		return nil, err
	}
	root0 := Thread{ID: Root, Status: Idle, CreatedAt: record.createdAt, UpdatedAt: record.updatedAt}
	if err := building.appendRecord(record0(root0)); err != nil {
		return nil, err
	}
	if err := syncDir(tmp); err != nil {
		return nil, err
	}
	final := filepath.Join(parent, id)
	if err := os.Rename(tmp, final); err != nil {
		if goSessionExists(root, id) { // another process imported it first
			return Open(root, id)
		}
		return nil, fmt.Errorf("import session %s: %w", id, err)
	}
	_ = syncDir(parent)
	return &Store{dir: final}, nil
}

func record0(t Thread) record { return record{Kind: "spawn", Thread: &t} }

// syncDir flushes a directory's entries where the platform can (it cannot on Windows).
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = handle.Sync()
	if cerr := handle.Close(); err == nil {
		err = cerr
	}
	return err
}

// removeStaleImports clears temporary directories an import that died left for this id. One still
// young may belong to an import running now, and is left alone.
func removeStaleImports(parent, id string) {
	matches, _ := filepath.Glob(filepath.Join(parent, ".import-"+id+"-*"))
	for _, path := range matches {
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > 10*time.Minute {
			_ = os.RemoveAll(path)
		}
	}
}

// OpenAny opens a session from either store: a Go session as it is, a TypeScript one by importing
// it. "latest" is the session most recently written in either store. Open is unchanged and knows
// only the Go store.
func OpenAny(root, id string) (*Store, error) {
	if id == "latest" {
		goList, tsList := List(root, 1), ListTypeScript(root, 1)
		switch {
		case len(tsList) > 0 && (len(goList) == 0 || tsList[0].UpdatedAt.After(goList[0].UpdatedAt)):
			return ImportTypeScript(root, tsList[0].ID)
		case len(goList) > 0:
			return Open(root, goList[0].ID)
		}
		return nil, fmt.Errorf("no session to resume in this project: %w", fs.ErrNotExist)
	}
	if !idPattern.MatchString(id) {
		return nil, fmt.Errorf("bad session id %q", id)
	}
	if goSessionExists(root, id) {
		return Open(root, id)
	}
	if IsTypeScriptSession(root, id) {
		return ImportTypeScript(root, id)
	}
	return nil, fmt.Errorf("no session %s in this project: %w", id, fs.ErrNotExist)
}

// ListTypeScript is a project's TypeScript-engine sessions that the Go store does not have yet,
// newest first, at most limit (0 for all), each marked TypeScript. One already imported is a Go
// session and is in List instead, so the two lists never name a session twice. Files that cannot
// be read as a session are left out, as the TypeScript engine's own list leaves them out.
func ListTypeScript(root string, limit int) []Summary {
	entries, _ := os.ReadDir(TypeScriptDirectory(root))
	var out []Summary
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || !idPattern.MatchString(id) || goSessionExists(root, id) {
			continue
		}
		record, err := readTypeScript(root, id)
		if err != nil {
			continue
		}
		out = append(out, Summary{ID: id, Title: record.title, UpdatedAt: record.updatedAt, TypeScript: true})
	}
	sortSummaries(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ListAny is the sessions of both stores, newest first, at most limit (0 for all): what a history
// view shows. Opening one with OpenAny imports it if it is a TypeScript session.
func ListAny(root string, limit int) []Summary {
	out := append(List(root, 0), ListTypeScript(root, 0)...)
	sortSummaries(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func sortSummaries(list []Summary) {
	sort.SliceStable(list, func(i, j int) bool {
		if !list[i].UpdatedAt.Equal(list[j].UpdatedAt) {
			return list[i].UpdatedAt.After(list[j].UpdatedAt)
		}
		return list[i].ID > list[j].ID
	})
}

// ---- reading the TypeScript record ----

type tsRecord struct {
	title, mode, provider, model string
	claudeSession, codexThread   string
	createdAt, updatedAt         time.Time
	messages                     []json.RawMessage
	approvals                    map[string]string
	engineSeen                   map[string]int
	journalApplied               int // journal lines replayed over the snapshot
}

// readTypeScript is the latest state of a TypeScript session: its snapshot, then the journal lines
// that extend that snapshot (loadSession in session.ts, with the same refusals, except that the
// snapshot's integrity checksum is not recomputed).
func readTypeScript(root, id string) (*tsRecord, error) {
	path := filepath.Join(TypeScriptDirectory(root), id+".json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no TypeScript-engine session %s in this project: %w", id, fs.ErrNotExist)
	}
	if err != nil {
		return nil, fmt.Errorf("session %s: %w: %v", id, ErrTypeScriptSession, err)
	}
	bad := func(why string) (*tsRecord, error) {
		return nil, fmt.Errorf("session %s: %w: %s (%s)", id, ErrTypeScriptSession, why, path)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return bad("the file is not a session record")
	}
	if got, ok := jsonString(fields["id"]); !ok || got != id {
		return bad("the file holds another session")
	}
	storedRoot, ok := jsonString(fields["root"])
	if !ok {
		return bad("the record names no project")
	}
	if !sameDirectory(storedRoot, root) {
		return bad("the session belongs to another project, " + storedRoot)
	}
	record := &tsRecord{}
	if json.Unmarshal(fields["messages"], &record.messages) != nil || !isJSONArray(fields["messages"]) {
		return bad("the record has no messages")
	}
	if !isJSONContainer(fields["approvals"]) {
		return bad("the record has no approvals")
	}
	if total, ok := jsonInteger(fields["totalRwf"]); !ok || total < 0 {
		return bad("the record's spend is not a whole, non-negative number")
	}
	if version, ok := jsonNumber(fields["schemaVersion"]); ok && version > tsSchemaVersion {
		return bad("the session was written by a newer Friday")
	}
	revision, ok := jsonInteger(fields["revision"])
	if !ok || revision < 0 {
		revision = 0
	}

	record.title, _ = jsonString(fields["title"])
	created, hasCreated := jsonNumber(fields["createdAt"])
	updated, hasUpdated := jsonNumber(fields["updatedAt"])
	if mode, _ := jsonString(fields["mode"]); tsModes[mode] {
		record.mode = mode
	}
	var selection struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	if json.Unmarshal(fields["modelSelection"], &selection) == nil {
		record.provider, record.model = selection.Provider, selection.Model
	}
	var approvals map[string]json.RawMessage
	_ = json.Unmarshal(fields["approvals"], &approvals)
	for scope, raw := range approvals {
		if decision, _ := jsonString(raw); decision == "allow" || decision == "deny" {
			if record.approvals == nil {
				record.approvals = map[string]string{}
			}
			record.approvals[scope] = decision
		}
	}
	record.claudeSession, _ = jsonString(fields["claudeSession"])
	record.codexThread, _ = jsonString(fields["codexThread"])
	var seen map[string]json.RawMessage
	_ = json.Unmarshal(fields["engineSeen"], &seen)
	for engine, raw := range seen {
		if n, ok := jsonInteger(raw); ok && n >= 0 {
			if record.engineSeen == nil {
				record.engineSeen = map[string]int{}
			}
			record.engineSeen[engine] = int(min(n, math.MaxInt32))
		}
	}

	journal, _ := os.ReadFile(filepath.Join(TypeScriptDirectory(root), id+".steps.jsonl"))
	for _, entry := range readTSJournal(journal, revision) {
		if entry.from > len(record.messages) {
			break
		}
		record.messages = append(record.messages[:entry.from:entry.from], entry.add...)
		if entry.hasTitle {
			record.title = entry.title
		}
		if entry.hasUpdated {
			updated, hasUpdated = entry.updatedAt, true
		}
		record.journalApplied++
	}

	// Times are milliseconds since 1970. A record without one borrows the other, then the file's.
	switch {
	case !hasCreated && !hasUpdated:
		if info, err := os.Stat(path); err == nil {
			created = float64(info.ModTime().UnixMilli())
		}
		updated = created
	case !hasCreated:
		created = updated
	case !hasUpdated:
		updated = created
	}
	record.createdAt, record.updatedAt = time.UnixMilli(int64(created)).UTC(), time.UnixMilli(int64(updated)).UTC()
	return record, nil
}

// The TypeScript engine's modes (ArchymedesMode) have the same names as policy's.
var tsModes = map[string]bool{"plan": true, "build": true, "auto": true, "defender": true}

type tsJournalEntry struct {
	from       int
	add        []json.RawMessage
	title      string
	hasTitle   bool
	updatedAt  float64
	hasUpdated bool
}

// A journal line ends with its own hash, added last by the writer.
var tsJournalHash = regexp.MustCompile(`,"hash":"([0-9a-f]{64})"\}$`)

// readTSJournal is the journal lines that extend snapshot revision base, in order (readJournal in
// session.ts). Leading lines for an older revision are skipped; after that, the first line that is
// torn, corrupt, out of sequence or for another revision ends the read.
//
// The hash is checked over the line's own bytes with the hash field cut off, which is what the
// writer hashed: it wrote JSON.stringify of the entry with the hash as the last key. A line whose
// hash is not its last key was not written by that writer, and ends the read like any corrupt one.
func readTSJournal(text []byte, base int64) []tsJournalEntry {
	var entries []tsJournalEntry
	for len(text) > 0 {
		newline := bytes.IndexByte(text, '\n')
		if newline < 0 {
			break // a torn last line: the append that wrote it never finished
		}
		line := text[:newline]
		text = text[newline+1:]
		var fields map[string]json.RawMessage
		if json.Unmarshal(line, &fields) != nil || fields == nil {
			break
		}
		match := tsJournalHash.FindSubmatchIndex(line)
		if match == nil {
			break
		}
		body := append(append([]byte{}, line[:match[0]]...), '}')
		if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != string(line[match[2]:match[3]]) {
			break
		}
		var add []json.RawMessage
		from, fromOK := jsonInteger(fields["from"])
		if !isJSONArray(fields["append"]) || json.Unmarshal(fields["append"], &add) != nil || !fromOK || from < 0 {
			break
		}
		entryBase, baseOK := jsonNumber(fields["base"])
		seq, seqOK := jsonNumber(fields["seq"])
		if len(entries) == 0 && baseOK && entryBase < float64(base) {
			continue
		}
		if !baseOK || entryBase != float64(base) || !seqOK || seq != float64(len(entries)+1) {
			break
		}
		entry := tsJournalEntry{from: int(min(from, math.MaxInt32)), add: add}
		entry.title, entry.hasTitle = jsonString(fields["title"])
		entry.updatedAt, entry.hasUpdated = jsonNumber(fields["updatedAt"])
		entries = append(entries, entry)
	}
	return entries
}

func jsonString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || bytes.TrimSpace(raw)[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func jsonNumber(raw json.RawMessage) (float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !(trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9')) {
		return 0, false
	}
	var n float64
	if json.Unmarshal(trimmed, &n) != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

// jsonInteger is a number JavaScript calls a safe integer.
func jsonInteger(raw json.RawMessage) (int64, bool) {
	n, ok := jsonNumber(raw)
	if !ok || n != math.Trunc(n) || math.Abs(n) > 1<<53-1 {
		return 0, false
	}
	return int64(n), true
}

func isJSONArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '['
}

// isJSONContainer is what JavaScript's `typeof x === "object" && x !== null` accepts.
func isJSONContainer(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
}

// sameDirectory compares two paths as the TypeScript loader does: resolved through symlinks where
// they exist, and without regard to case on Windows.
func sameDirectory(a, b string) bool {
	resolve := func(path string) string {
		abs, err := filepath.Abs(path)
		if err != nil {
			abs = filepath.Clean(path)
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			return real
		}
		return abs
	}
	a, b = resolve(a), resolve(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// ---- converting the conversation ----

type tsCall struct {
	id, name, input string
}

type tsMessage struct {
	role     string
	content  string
	internal bool
	calls    []tsCall // assistant: the calls that are well formed
	callID   string   // tool
}

func parseTSMessage(raw json.RawMessage) (tsMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return tsMessage{}, false
	}
	m := tsMessage{}
	m.role, _ = jsonString(fields["role"])
	m.content, _ = jsonString(fields["content"])
	m.internal = string(bytes.TrimSpace(fields["internal"])) == "true"
	m.callID, _ = jsonString(fields["toolCallId"])

	// Image bytes the record still carries become the note withoutImageData would have left.
	var images []json.RawMessage
	if isJSONArray(fields["images"]) && json.Unmarshal(fields["images"], &images) == nil && len(images) > 0 {
		label := "image attached"
		if m.role == "tool" {
			label = "image viewed, not kept"
		}
		notes := make([]string, 0, len(images))
		for _, image := range images {
			var fields struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(image, &fields)
			notes = append(notes, label+": "+fields.Path)
		}
		m.content += "\n\n[" + strings.Join(notes, "; ") + "]"
	}

	var calls []json.RawMessage
	if m.role == "assistant" && isJSONArray(fields["toolCalls"]) && json.Unmarshal(fields["toolCalls"], &calls) == nil {
		for _, raw := range calls {
			var call map[string]json.RawMessage
			if json.Unmarshal(raw, &call) != nil || call == nil {
				continue
			}
			id, _ := jsonString(call["id"])
			name, _ := jsonString(call["name"])
			input, ok := toolInput(call["arguments"])
			if id == "" || name == "" || !ok {
				continue
			}
			m.calls = append(m.calls, tsCall{id: id, name: name, input: input})
		}
	}
	return m, true
}

// toolInput is a call's arguments as the JSON object text Fantasy keeps: the record's own bytes,
// compacted. Absent or null arguments are an empty object; arguments kept as a string that is
// itself a JSON object are that object. Anything else is not a call a provider would accept.
func toolInput(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "{}", true
	}
	if trimmed[0] == '"' {
		text, _ := jsonString(trimmed)
		trimmed = bytes.TrimSpace([]byte(text))
		if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
			return "", false
		}
	}
	if trimmed[0] != '{' {
		return "", false
	}
	var out bytes.Buffer
	if json.Compact(&out, trimmed) != nil {
		return "", false
	}
	return out.String(), true
}

type converted struct {
	message fantasy.Message
	// last is the index of the last TypeScript message this one was made from.
	last int
	// droppable: an internal message with no tool calls, which may be left out.
	droppable bool
}

// convertTypeScript turns the TypeScript engine's messages into a conversation the Go engine can
// send to any provider, and reports for each resulting message the index of the last source message
// it came from. See the note at the top of this file for what is kept.
func convertTypeScript(source []json.RawMessage) ([]fantasy.Message, []int) {
	parsed := make([]tsMessage, len(source))
	for i, raw := range source {
		parsed[i], _ = parseTSMessage(raw) // one that does not parse has no role, and is skipped
	}

	// Pair calls with results, and drop what has no text and no pair.
	var kept []converted
	usedCallIDs := map[string]bool{}
	for i := 0; i < len(parsed); i++ {
		m := parsed[i]
		switch m.role {
		case "user":
			if strings.TrimSpace(m.content) == "" {
				continue
			}
			kept = append(kept, converted{message: fantasy.NewUserMessage(m.content), last: i, droppable: m.internal})
		case "assistant":
			// Candidates: calls with an id no earlier kept call has, the first of each id here.
			candidates := map[string]tsCall{}
			for _, call := range m.calls {
				if _, twice := candidates[call.id]; !twice && !usedCallIDs[call.id] {
					candidates[call.id] = call
				}
			}
			// Results: the run of tool messages right after, the first for each candidate.
			answered := map[string]bool{}
			var results []fantasy.MessagePart
			end, lastResult := i, i
			for end+1 < len(parsed) && parsed[end+1].role == "tool" {
				end++
				result := parsed[end]
				if _, ok := candidates[result.callID]; !ok || answered[result.callID] {
					continue
				}
				answered[result.callID] = true
				results = append(results, fantasy.ToolResultPart{ToolCallID: result.callID, Output: fantasy.ToolResultOutputContentText{Text: result.content}})
				lastResult = end
			}
			var parts []fantasy.MessagePart
			if strings.TrimSpace(m.content) != "" {
				parts = append(parts, fantasy.TextPart{Text: m.content})
			}
			for _, call := range m.calls {
				if candidate, ok := candidates[call.id]; ok && answered[call.id] && candidate == call {
					delete(candidates, call.id) // a second call with this id in the same message is not kept
					usedCallIDs[call.id] = true
					parts = append(parts, fantasy.ToolCallPart{ToolCallID: call.id, ToolName: call.name, Input: call.input})
				}
			}
			if len(parts) > 0 {
				kept = append(kept, converted{message: fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: parts}, last: i, droppable: m.internal && len(results) == 0})
			}
			if len(results) > 0 {
				kept = append(kept, converted{message: fantasy.Message{Role: fantasy.MessageRoleTool, Content: results}, last: lastResult})
			}
			i = end
		}
		// system: the Go engine writes its own. tool, here: a result with no call before it.
		// Anything else is not a message.
	}

	// Leave out internal messages, except where that would put two of a role together.
	messages := make([]fantasy.Message, 0, len(kept))
	sources := make([]int, 0, len(kept))
	for i, c := range kept {
		if c.droppable {
			var before, after fantasy.MessageRole // "" at either end of the conversation
			if len(messages) > 0 {
				before = messages[len(messages)-1].Role
			}
			for _, later := range kept[i+1:] {
				if !later.droppable {
					after = later.message.Role
					break
				}
			}
			if !internalMustStay(c.message.Role, before, after) {
				continue
			}
		}
		messages = append(messages, c.message)
		sources = append(sources, c.last)
	}

	// The store's own rule, last. The pairing above is stricter, so this drops nothing; it is here
	// so that what this writes is by construction what a load accepts.
	if completed := Complete(messages); len(completed) != len(messages) {
		return completed, nil
	}
	return messages, sources
}

// internalMustStay decides for an internal message between its neighbours (a role, or "" at an end
// of the conversation; the next neighbour is the next message that will itself stay).
func internalMustStay(role, before, after fantasy.MessageRole) bool {
	switch role {
	case fantasy.MessageRoleUser:
		// Between two assistant messages, or opening a conversation whose next message is the
		// assistant's.
		return after == fantasy.MessageRoleAssistant && (before == fantasy.MessageRoleAssistant || before == "")
	case fantasy.MessageRoleAssistant:
		// Between two user messages, or after the last user message (the next request would
		// follow it directly).
		return before == fantasy.MessageRoleUser && (after == fantasy.MessageRoleUser || after == "")
	}
	return false
}

// seenAfterImport translates "an outside engine has seen the first n TypeScript messages" into
// imported messages: those made wholly from the first n. Rounded down, so an engine is told again
// rather than never.
func seenAfterImport(sources []int, n int) int {
	seen := 0
	for _, last := range sources {
		if last >= n {
			break
		}
		seen++
	}
	return seen
}
