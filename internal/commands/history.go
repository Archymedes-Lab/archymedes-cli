package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chrisnkuno/friday-cli/internal/core/thread"
	"github.com/chrisnkuno/friday-cli/internal/render"
	"github.com/chrisnkuno/friday-cli/internal/theme"
)

// History is read from both places a project's sessions are kept: the Go engine's folders
// (.archymedes/go-sessions/<id>/, internal/core/thread) and the TypeScript engine's files
// (.archymedes/sessions/<id>.json, packages/core/src/cli/session.ts). Nothing is indexed: a search
// reads the files, in parallel, newest first, within the bounds below. That is the TypeScript
// command's own fallback (commands/chat-history.ts: searchHistory) made the only path, so history
// needs neither the TypeScript agent nor the Rust index beside it.

const (
	// sessionsListed and historyListed are how many `--sessions` and `history` print, as before.
	sessionsListed = 20
	historyListed  = 30
	// searchShown is how many matches a search prints (the newest).
	searchShown = 20
	// maxSearched bounds a search: the newest this many sessions by file time are read.
	maxSearched = 5000
	// maxSessionBytes bounds one session file; a larger one is not read (a session is text).
	maxSessionBytes = 64 << 20
	// usageDays is the window of the turns-per-day chart.
	usageDays = 14

	storeGo = "go"
	storeTS = "ts"
)

// sessionEntry is one past session, from either store.
type sessionEntry struct {
	ID        string
	Title     string
	UpdatedAt time.Time
	// Store is which engine wrote it: storeGo or storeTS.
	Store string
	// Turns are the requests a person made; Messages is every stored message.
	Turns    int
	Messages int
	// Snippet is where a search matched, for a search result.
	Snippet string
}

// replayMessage is one message of a stored conversation, in the one shape both stores reduce to.
type replayMessage struct {
	role     string // user, assistant, tool, system
	text     string
	internal bool
	toolName string // for a tool result
	calls    []replayCall
}

type replayCall struct {
	name string
	args json.RawMessage
}

// conversation is a whole session read back.
type conversation struct {
	sessionEntry
	messages []replayMessage
}

func tsSessionsDir(root string) string { return filepath.Join(root, ".archymedes", "sessions") }

// --- the TypeScript engine's store -------------------------------------------------------------

// flexString reads a JSON string, and keeps anything else as its JSON text: a message whose
// content is not a string must not make its whole session unreadable.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	var s string
	if json.Unmarshal(data, &s) == nil {
		*f = flexString(s)
		return nil
	}
	if string(data) != "null" {
		*f = flexString(data)
	}
	return nil
}

type tsMessage struct {
	Role      string     `json:"role"`
	Content   flexString `json:"content"`
	Internal  bool       `json:"internal"`
	Name      string     `json:"name"`
	ToolCalls []struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"toolCalls"`
}

type tsRecord struct {
	SchemaVersion *float64        `json:"schemaVersion"`
	Revision      *float64        `json:"revision"`
	ID            string          `json:"id"`
	Root          *string         `json:"root"`
	Title         string          `json:"title"`
	UpdatedAt     float64         `json:"updatedAt"`
	Messages      *[]tsMessage    `json:"messages"`
	Approvals     json.RawMessage `json:"approvals"`
	TotalRwf      *float64        `json:"totalRwf"`
}

// tsJournalEntry is one line of <id>.steps.jsonl: the messages a step added to a snapshot.
type tsJournalEntry struct {
	Base      float64      `json:"base"`
	Seq       float64      `json:"seq"`
	From      *float64     `json:"from"`
	Append    *[]tsMessage `json:"append"`
	Title     string       `json:"title"`
	UpdatedAt float64      `json:"updatedAt"`
}

// sameFolder is whether two paths name one folder, through symlinks; case is ignored on Windows.
func sameFolder(a, b string) bool {
	resolve := func(p string) string {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			return real
		}
		return filepath.Clean(abs)
	}
	left, right := resolve(a), resolve(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func readBounded(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxSessionBytes {
		return nil, fmt.Errorf("%s is larger than %d MB", filepath.Base(path), maxSessionBytes>>20)
	}
	return os.ReadFile(path)
}

// parseTSSnapshot is parseSnapshot in session.ts: a record is this project's session only if its
// id is the file's, its root is this folder, and it has the shape a session has. A record from a
// newer schema is not guessed at. (The integrity checksum is not recomputed here: it is a hash of
// JavaScript's own serialisation, and a list that hid a session over it would help nobody.)
func parseTSSnapshot(data []byte, id, root string) (*tsRecord, bool) {
	var rec tsRecord
	if json.Unmarshal(data, &rec) != nil {
		return nil, false
	}
	if rec.ID != id || rec.Root == nil || !sameFolder(*rec.Root, root) {
		return nil, false
	}
	if rec.Messages == nil {
		return nil, false
	}
	if approvals := bytes.TrimSpace(rec.Approvals); len(approvals) == 0 || approvals[0] != '{' {
		return nil, false
	}
	if rec.TotalRwf == nil || *rec.TotalRwf < 0 || *rec.TotalRwf != float64(int64(*rec.TotalRwf)) {
		return nil, false
	}
	if rec.SchemaVersion != nil && *rec.SchemaVersion > 2 {
		return nil, false
	}
	return &rec, true
}

// applyTSJournal lays the step journal over a snapshot, as loadSession does: the lines that extend
// this revision, in order, stopping at the first that is torn, out of sequence or for another
// revision. (Each line's own hash is not verified, for the reason parseTSSnapshot gives.)
func applyTSJournal(rec *tsRecord, journal []byte) {
	base := 0.0
	if rec.Revision != nil && *rec.Revision >= 0 {
		base = *rec.Revision
	}
	applied := 0
	for len(journal) > 0 {
		newline := bytes.IndexByte(journal, '\n')
		if newline < 0 {
			return // a torn last line: the append that wrote it never finished
		}
		line := journal[:newline]
		journal = journal[newline+1:]
		var entry tsJournalEntry
		if json.Unmarshal(line, &entry) != nil || entry.Append == nil || entry.From == nil || *entry.From < 0 {
			return
		}
		if applied == 0 && entry.Base < base {
			continue
		}
		if entry.Base != base || entry.Seq != float64(applied+1) {
			return
		}
		from := int(*entry.From)
		if from > len(*rec.Messages) {
			return
		}
		messages := append((*rec.Messages)[:from:from], *entry.Append...)
		rec.Messages = &messages
		rec.Title, rec.UpdatedAt = entry.Title, entry.UpdatedAt
		applied++
	}
}

// loadTS reads one TypeScript-engine session whole; ok is false when there is none by that id
// for this project.
func loadTS(root, id string) (conversation, bool) {
	if !safeSessionID.MatchString(id) {
		return conversation{}, false
	}
	data, err := readBounded(filepath.Join(tsSessionsDir(root), id+".json"))
	if err != nil {
		return conversation{}, false
	}
	rec, ok := parseTSSnapshot(data, id, root)
	if !ok {
		return conversation{}, false
	}
	if journal, err := readBounded(filepath.Join(tsSessionsDir(root), id+".steps.jsonl")); err == nil {
		applyTSJournal(rec, journal)
	}
	conv := conversation{sessionEntry: sessionEntry{
		ID: rec.ID, Title: rec.Title, UpdatedAt: time.UnixMilli(int64(rec.UpdatedAt)), Store: storeTS, Messages: len(*rec.Messages),
	}}
	for _, m := range *rec.Messages {
		msg := replayMessage{role: m.Role, text: string(m.Content), internal: m.Internal, toolName: m.Name}
		for _, call := range m.ToolCalls {
			msg.calls = append(msg.calls, replayCall{name: call.Name, args: call.Arguments})
		}
		conv.messages = append(conv.messages, msg)
	}
	conv.Turns = countTurns(conv.messages)
	return conv, true
}

// --- the Go engine's store ---------------------------------------------------------------------

type goMessage struct {
	Role    string `json:"role"`
	Content []struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	} `json:"content"`
}

type goMeta struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// stringLeaves collects every string in a decoded JSON value, in order.
func stringLeaves(v any, out *[]string) {
	switch t := v.(type) {
	case string:
		if t != "" {
			*out = append(*out, t)
		}
	case []any:
		for _, item := range t {
			stringLeaves(item, out)
		}
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if k != "provider_options" && k != "tool_call_id" && k != "client_metadata" {
				stringLeaves(t[k], out)
			}
		}
	}
}

// goMessages reduces a Go-engine conversation (fantasy messages: a role and typed parts) to the
// replay shape. A tool call keeps its name and arguments; a tool result keeps its text, which a
// search reads and a replay leaves out.
func goMessages(data []byte) ([]replayMessage, error) {
	var stored []goMessage
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, err
	}
	out := make([]replayMessage, 0, len(stored))
	for _, m := range stored {
		msg := replayMessage{role: m.Role}
		var texts []string
		for _, part := range m.Content {
			var fields map[string]any
			if json.Unmarshal(part.Data, &fields) != nil {
				continue
			}
			switch part.Type {
			case "text":
				if s, _ := fields["text"].(string); s != "" {
					texts = append(texts, s)
				}
			case "reasoning":
				// The model's private working, never part of what was said.
			case "tool-call":
				name, _ := fields["tool_name"].(string)
				input, _ := fields["input"].(string)
				msg.calls = append(msg.calls, replayCall{name: name, args: json.RawMessage(input)})
			case "tool-result":
				msg.role = "tool"
				stringLeaves(fields["output"], &texts)
			default:
				stringLeaves(map[string]any(fields), &texts)
			}
		}
		msg.text = strings.Join(texts, "\n")
		out = append(out, msg)
	}
	return out, nil
}

// loadGo reads one Go-engine session whole.
func loadGo(root, id string) (conversation, bool) {
	if !sessionIDPattern.MatchString(id) {
		return conversation{}, false
	}
	dir := filepath.Join(thread.Directory(root), id)
	metaData, err := readBounded(filepath.Join(dir, "session.json"))
	if err != nil {
		return conversation{}, false
	}
	var meta goMeta
	if json.Unmarshal(metaData, &meta) != nil || meta.ID != id {
		return conversation{}, false
	}
	conv := conversation{sessionEntry: sessionEntry{ID: meta.ID, Title: meta.Title, UpdatedAt: meta.UpdatedAt, Store: storeGo}}
	if data, err := readBounded(filepath.Join(dir, thread.Root+".json")); err == nil {
		if messages, err := goMessages(data); err == nil {
			conv.messages = messages
		}
	}
	conv.Messages = len(conv.messages)
	conv.Turns = countTurns(conv.messages)
	return conv, true
}

// --- both stores together ----------------------------------------------------------------------

// countTurns counts the requests a person made: user messages that are not Friday's own.
func countTurns(messages []replayMessage) int {
	n := 0
	for _, m := range messages {
		if m.role == "user" && !m.internal {
			n++
		}
	}
	return n
}

// searchText is what a search reads: everything said and done in the conversation, never the
// system prompt or Friday's internal prompts (summarizeSession in chat-history.ts).
func searchText(messages []replayMessage) string {
	var parts []string
	for _, m := range messages {
		if m.role == "system" || m.internal {
			continue
		}
		if m.toolName != "" {
			parts = append(parts, m.toolName)
		}
		if m.text != "" {
			parts = append(parts, m.text)
		}
		for _, call := range m.calls {
			args := string(call.args)
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			parts = append(parts, call.name, args)
		}
	}
	return strings.Join(parts, "\n")
}

// newerFirst is the one order every list here uses, and it is total: later first, then the id
// (which starts with the session's start time) descending, then the store. No two distinct
// entries compare equal, so the order does not depend on how the folders happened to be read.
func newerFirst(a, b sessionEntry) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	if a.ID != b.ID {
		return a.ID > b.ID
	}
	return a.Store < b.Store
}

// sortSessions orders entries newest first and keeps one entry per id (the newest): a session the
// Go engine continued from the TypeScript engine's file is one session.
func sortSessions(entries []sessionEntry) []sessionEntry {
	sort.SliceStable(entries, func(i, j int) bool { return newerFirst(entries[i], entries[j]) })
	seen := make(map[string]bool, len(entries))
	out := entries[:0]
	for _, e := range entries {
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		out = append(out, e)
	}
	return out
}

// candidate is a session on disk before it is read: where it is and when its file last changed.
type candidate struct {
	id      string
	store   string
	changed time.Time
}

// candidates lists every session file of this project in both stores, newest file first.
func candidates(root string) []candidate {
	var out []candidate
	if entries, err := os.ReadDir(tsSessionsDir(root)); err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".json") {
				continue
			}
			id := strings.TrimSuffix(name, ".json")
			if !safeSessionID.MatchString(id) {
				continue
			}
			changed := time.Time{}
			if info, err := e.Info(); err == nil {
				changed = info.ModTime()
			}
			out = append(out, candidate{id: id, store: storeTS, changed: changed})
		}
	}
	if entries, err := os.ReadDir(thread.Directory(root)); err == nil {
		for _, e := range entries {
			if !e.IsDir() || !sessionIDPattern.MatchString(e.Name()) {
				continue
			}
			info, err := os.Stat(filepath.Join(thread.Directory(root), e.Name(), "session.json"))
			if err != nil {
				continue
			}
			out = append(out, candidate{id: e.Name(), store: storeGo, changed: info.ModTime()})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].changed.Equal(out[j].changed) {
			return out[i].changed.After(out[j].changed)
		}
		if out[i].id != out[j].id {
			return out[i].id > out[j].id
		}
		return out[i].store < out[j].store
	})
	return out
}

// eachCandidate runs visit over the candidates on a few goroutines and gathers what it returns.
func eachCandidate(list []candidate, visit func(candidate) (sessionEntry, bool)) []sessionEntry {
	workers := min(max(runtime.NumCPU(), 2), 8)
	var (
		mu  sync.Mutex
		out []sessionEntry
		wg  sync.WaitGroup
	)
	next := make(chan candidate)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for cand := range next {
				if entry, ok := visit(cand); ok {
					mu.Lock()
					out = append(out, entry)
					mu.Unlock()
				}
			}
		}()
	}
	for _, cand := range list {
		next <- cand
	}
	close(next)
	wg.Wait()
	return out
}

func loadConversation(root string, cand candidate) (conversation, bool) {
	if cand.store == storeTS {
		return loadTS(root, cand.id)
	}
	return loadGo(root, cand.id)
}

// listSessions is this project's sessions from both stores, newest first, at most limit (0 for
// all). A file that is not a session of this project is left out, never an error.
func listSessions(root string, limit int) []sessionEntry {
	var entries []sessionEntry
	// The Go store's list is the engine's own (session.json only); its turns are counted below,
	// for the rows that are shown.
	for _, s := range thread.List(root, 0) {
		entries = append(entries, sessionEntry{ID: s.ID, Title: s.Title, UpdatedAt: s.UpdatedAt, Store: storeGo, Turns: -1})
	}
	var ts []candidate
	for _, cand := range candidates(root) {
		if cand.store == storeTS {
			ts = append(ts, cand)
		}
	}
	entries = append(entries, eachCandidate(ts, func(cand candidate) (sessionEntry, bool) {
		conv, ok := loadTS(root, cand.id)
		return conv.sessionEntry, ok
	})...)
	entries = sortSessions(entries)
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	for i := range entries {
		if entries[i].Turns < 0 {
			entries[i].Turns = 0
			if conv, ok := loadGo(root, entries[i].ID); ok {
				entries[i].Turns, entries[i].Messages = conv.Turns, conv.Messages
			}
		}
	}
	return entries
}

var queryWord = regexp.MustCompile(`[\p{L}\p{N}_-]+`)

// queryTerms are the words of a query, lower-cased: runs of letters, digits, _ and -.
func queryTerms(query string) []string {
	return queryWord.FindAllString(strings.ToLower(strings.TrimSpace(query)), -1)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// haystack is the lower-cased text a session is matched against: its title, then its conversation.
func haystack(conv conversation) string {
	return strings.ToLower(conv.Title) + "\n" + strings.ToLower(searchText(conv.messages))
}

// matches is the rule: every word of the query occurs somewhere in the session. Words may be
// apart, and across markdown or tool JSON, so `money test` finds `**money** test`.
func matches(hay string, terms []string) bool {
	if len(terms) == 0 {
		return false
	}
	for _, term := range terms {
		if !strings.Contains(hay, term) {
			return false
		}
	}
	return true
}

// snippet is a line of the conversation around the first word that matched.
func snippet(text string, terms []string) string {
	for _, term := range terms {
		re, err := regexp.Compile("(?i)" + regexp.QuoteMeta(term))
		if err != nil {
			continue
		}
		at := re.FindStringIndex(text)
		if at == nil {
			continue
		}
		start, end := at[0], at[1]
		for n := 0; start > 0 && n < 40; n++ {
			start--
			for start > 0 && text[start]&0xC0 == 0x80 {
				start--
			}
		}
		for n := 0; end < len(text) && n < 60; n++ {
			end++
			for end < len(text) && text[end]&0xC0 == 0x80 {
				end++
			}
		}
		return strings.Join(strings.Fields(text[start:end]), " ")
	}
	return ""
}

// searchSessions is every session of this project whose title or conversation has every word of
// query, newest first. The newest maxSearched session files are read; searched says how many.
func searchSessions(root, query string) (hits []sessionEntry, searched int) {
	terms := queryTerms(query)
	list := candidates(root)
	if len(list) > maxSearched {
		list = list[:maxSearched]
	}
	if len(terms) == 0 {
		return nil, len(list)
	}
	hits = eachCandidate(list, func(cand candidate) (sessionEntry, bool) {
		if !mayContain(root, cand, terms) {
			return sessionEntry{}, false
		}
		conv, ok := loadConversation(root, cand)
		if !ok || !matches(haystack(conv), terms) {
			return sessionEntry{}, false
		}
		entry := conv.sessionEntry
		entry.Snippet = snippet(searchText(conv.messages), terms)
		return entry, true
	})
	return sortSessions(hits), len(list)
}

// mayContain is a cheap no: a session whose files do not hold a word anywhere cannot hold it in
// its conversation, so it is not parsed. Only plain ASCII words are judged this way, since JSON
// may write any other character as an escape; a maybe is settled by reading the session properly.
func mayContain(root string, cand candidate, terms []string) bool {
	var files []string
	if cand.store == storeTS {
		files = []string{filepath.Join(tsSessionsDir(root), cand.id+".json"), filepath.Join(tsSessionsDir(root), cand.id+".steps.jsonl")}
	} else {
		dir := filepath.Join(thread.Directory(root), cand.id)
		files = []string{filepath.Join(dir, "session.json"), filepath.Join(dir, thread.Root+".json")}
	}
	var raw []byte
	for _, file := range files {
		data, err := readBounded(file)
		if err != nil {
			continue
		}
		raw = append(append(raw, bytes.ToLower(data)...), '\n')
	}
	for _, term := range terms {
		if isASCII(term) && !bytes.Contains(raw, []byte(term)) {
			return false
		}
	}
	return true
}

// safeSessionID is what a session's file may be named (delete-session.ts: SAFE_ID).
var safeSessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// deleteSession removes one session completely, from whichever store has it: the TypeScript
// engine's snapshot, step journal, event journal and recovery batch, and the Go engine's folder.
// Everything is under this project's own .archymedes, so it can never reach another project's.
func deleteSession(root, id string) (deleted bool, reason string, err error) {
	if !safeSessionID.MatchString(id) {
		return false, fmt.Sprintf("%q is not a session id.", id), nil
	}
	base := filepath.Join(root, ".archymedes")
	removed := false
	for _, file := range []string{
		filepath.Join(base, "sessions", id+".json"),
		filepath.Join(base, "sessions", id+".steps.jsonl"),
		filepath.Join(base, "events", id+".jsonl"),
		filepath.Join(base, "recovery", id+".json"),
	} {
		switch rmErr := os.Remove(file); {
		case rmErr == nil:
			removed = true
		case !errors.Is(rmErr, fs.ErrNotExist):
			return removed, "", rmErr
		}
	}
	if sessionIDPattern.MatchString(id) {
		dir := filepath.Join(thread.Directory(root), id)
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			if rmErr := os.RemoveAll(dir); rmErr != nil {
				return removed, "", rmErr
			}
			removed = true
		}
	}
	if !removed {
		return false, "No session " + id + " in this project.", nil
	}
	return true, "", nil
}

// --- the command -------------------------------------------------------------------------------

// historyCommand is `friday history …` read (parseHistoryCommand in chat-history.ts).
type historyCommand struct {
	kind   string // list, search, status, show, resume, delete, invalid
	query  string
	id     string
	turns  int // for show: the last N turns; 0 is all
	all    bool
	reason string
}

func parseHistory(words []string) historyCommand {
	rest := strings.TrimSpace(strings.Join(words, " "))
	// Outside a session a bare `friday history` prints the list.
	if rest == "" || rest == "list" {
		return historyCommand{kind: "list"}
	}
	if rest == "status" || rest == "doctor" {
		return historyCommand{kind: "status"}
	}
	fields := strings.Fields(rest)
	verb, argument := fields[0], strings.Join(fields[1:], " ")
	switch verb {
	case "search", "find":
		if argument == "" {
			return historyCommand{kind: "invalid", reason: "friday history search needs something to search for."}
		}
		return historyCommand{kind: "search", query: argument}
	case "delete", "remove", "rm":
		switch {
		case argument == "--all" || argument == "all":
			return historyCommand{kind: "delete", all: true}
		case argument == "":
			return historyCommand{kind: "invalid", reason: "friday history delete needs a session id. Run friday history to see them."}
		case sessionIDPattern.MatchString(argument):
			return historyCommand{kind: "delete", id: argument}
		}
		return historyCommand{kind: "invalid", reason: fmt.Sprintf("%q is not a session id. Run friday history list to see them.", argument)}
	case "resume", "open":
		if argument == "" {
			return historyCommand{kind: "resume"}
		}
		if argument == "latest" || sessionIDPattern.MatchString(argument) {
			return historyCommand{kind: "resume", id: argument}
		}
		return historyCommand{kind: "invalid", reason: fmt.Sprintf("%q is not a session id. Run friday history to see them.", argument)}
	}
	if sessionIDPattern.MatchString(verb) {
		cmd := historyCommand{kind: "show", id: verb}
		if n, err := strconv.Atoi(argument); err == nil && n >= 0 && !strings.HasPrefix(argument, "+") {
			cmd.turns = n
		}
		return cmd
	}
	return historyCommand{kind: "invalid", reason: fmt.Sprintf(`friday history takes "list", a session id, "search <text>", "delete <id>", "status", or "resume" — not %q.`, verb)}
}

// runSessions is `friday --sessions`: id, when, title, newest first.
func (c *command) runSessions() int {
	sessions := listSessions(c.env.Cwd, sessionsListed)
	if len(sessions) == 0 {
		c.outf("No sessions in this project yet.\n")
		return ExitOK
	}
	for _, s := range sessions {
		c.outf("%s  %s  %s\n", c.paint(ansiCyan, s.ID), s.UpdatedAt.In(c.env.Now().Location()).Format("2006-01-02 15:04"), s.Title)
	}
	return ExitOK
}

func (c *command) runHistory() int {
	cmd := parseHistory(c.inv.words)
	root := c.env.Cwd
	switch cmd.kind {
	case "invalid":
		c.errf("%s\n", cmd.reason)
		return ExitUsage
	case "status":
		goCount, tsCount := 0, 0
		for _, cand := range candidates(root) {
			if cand.store == storeGo {
				goCount++
			} else {
				tsCount++
			}
		}
		c.outf("portable JSON history: active\n")
		c.outf("Sessions are listed and searched straight from their files; there is no index to build.\n")
		c.outf("%d from the Go engine (%s), %d from the TypeScript engine (%s)\n",
			goCount, filepath.Join(".archymedes", "go-sessions"), tsCount, filepath.Join(".archymedes", "sessions"))
		return ExitOK
	case "show":
		conv, ok := findConversation(root, cmd.id)
		if !ok {
			c.errf("No session %s. Run friday history to list them.\n", cmd.id)
			return ExitUsage
		}
		c.outf("%s\n", c.renderReplay(conv, cmd.turns))
		return ExitOK
	case "resume":
		// With someone at the keyboard this line opens a session, and Run left it to the caller.
		suffix := ""
		if cmd.id != "" {
			suffix = " " + cmd.id
		}
		c.errf("Use friday --resume%s to continue a session.\n", suffix)
		return ExitUsage
	case "delete":
		if cmd.all || cmd.id == "" {
			c.errf("Run /history delete --all inside friday; it asks before deleting anything.\n")
			return ExitUsage
		}
		deleted, reason, err := deleteSession(root, cmd.id)
		if err != nil {
			c.errf("Could not delete %s: %v\n", cmd.id, err)
			return ExitFailed
		}
		if !deleted {
			c.errf("%s\n", reason)
			return ExitUsage
		}
		c.outf("Deleted %s.\n", cmd.id)
		return ExitOK
	case "search":
		hits, searched := searchSessions(root, cmd.query)
		plural := "es"
		if len(hits) == 1 {
			plural = ""
		}
		c.outf("%s\n", c.paint(ansiBold, fmt.Sprintf("%q %s %d match%s", cmd.query, c.glyph.middot, len(hits), plural)))
		shown := hits
		if len(shown) > searchShown {
			shown = shown[:searchShown]
		}
		c.outf("%s\n", c.renderHistoryList(shown))
		if len(hits) > len(shown) {
			c.outf("  %s\n", c.paint(ansiDim, fmt.Sprintf("the %d newest of %d are shown; add a word to narrow it", len(shown), len(hits))))
		}
		if searched == maxSearched {
			c.outf("  %s\n", c.paint(ansiDim, fmt.Sprintf("the %d most recently changed sessions were searched", maxSearched)))
		}
		return ExitOK
	default:
		entries := listSessions(root, historyListed)
		c.outf("%s\n", c.renderHistoryList(entries))
		if usage := c.renderHistoryUsage(entries); usage != "" {
			c.outf("%s\n", usage)
		}
		return ExitOK
	}
}

// findConversation reads a session by id from whichever store has it; the newer when both do.
func findConversation(root, id string) (conversation, bool) {
	ts, okTS := loadTS(root, id)
	goConv, okGo := loadGo(root, id)
	switch {
	case okTS && okGo:
		if goConv.UpdatedAt.After(ts.UpdatedAt) {
			return goConv, true
		}
		return ts, true
	case okTS:
		return ts, true
	}
	return goConv, okGo
}

// relativeTime is how long ago, in the units a person would say out loud.
func relativeTime(at, now time.Time) string {
	seconds := int64(now.Sub(at).Round(time.Second) / time.Second)
	if seconds < 0 {
		seconds = 0
	}
	round := func(n, by int64) int64 { return (n + by/2) / by }
	if seconds < 60 {
		return "just now"
	}
	minutes := round(seconds, 60)
	if minutes < 60 {
		return fmt.Sprintf("%dm ago", minutes)
	}
	hours := round(minutes, 60)
	if hours < 24 {
		return fmt.Sprintf("%dh ago", hours)
	}
	days := round(hours, 24)
	if days < 30 {
		return fmt.Sprintf("%dd ago", days)
	}
	months := round(days, 30)
	if months < 12 {
		return fmt.Sprintf("%dmo ago", months)
	}
	return fmt.Sprintf("%dy ago", round(months, 12))
}

func turnsLabel(n int) string {
	if n == 1 {
		return "1 turn"
	}
	return fmt.Sprintf("%d turns", n)
}

// renderHistoryList is the list view: what it was, how recent, how long, and the id that reads it
// back or resumes it. Every line fits the terminal's width.
func (c *command) renderHistoryList(entries []sessionEntry) string {
	if len(entries) == 0 {
		return "  " + c.paint(ansiDim, "no past sessions in this project yet")
	}
	now, width := c.env.Now(), c.env.Width
	longest := 0
	for _, e := range entries {
		longest = max(longest, len([]rune(e.Title)))
	}
	titleWidth := min(max(longest, len("untitled")), max(16, width-58))
	var lines []string
	for _, e := range entries {
		title := e.Title
		if title == "" {
			title = "untitled"
		}
		title = padRight(clip(title, titleWidth, c.glyph.ellipsis), titleWidth)
		meta := fmt.Sprintf("%s %s %s %s %s", relativeTime(e.UpdatedAt, now), c.glyph.middot, turnsLabel(e.Turns), c.glyph.middot, e.ID)
		row := clip("  "+title+"  "+meta, width, c.glyph.ellipsis)
		if cut := len([]rune("  " + title + "  ")); len([]rune(row)) > cut {
			runes := []rune(row)
			row = string(runes[:cut]) + c.paint(ansiDim, string(runes[cut:]))
		}
		lines = append(lines, row)
		if e.Snippet != "" {
			lines = append(lines, c.paint(ansiDim, clip("    "+e.Snippet, width, c.glyph.ellipsis)))
		}
	}
	hint := fmt.Sprintf("friday history <id> to read one %s friday --resume <id> to continue it %s friday history search <words>", c.glyph.middot, c.glyph.middot)
	lines = append(lines, "  "+c.paint(ansiDim, clip(hint, max(0, width-2), c.glyph.ellipsis)))
	return strings.Join(lines, "\n")
}

// renderHistoryUsage is turns per day over the last fortnight. A day with no work is drawn as an
// empty bar, because the gap is the information; nothing at all is drawn when there was no work.
func (c *command) renderHistoryUsage(entries []sessionEntry) string {
	if len(entries) == 0 {
		return ""
	}
	now := c.env.Now()
	loc := now.Location()
	startOfDay := func(t time.Time) time.Time {
		y, m, d := t.In(loc).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, loc)
	}
	today := startOfDay(now)
	days := make([]time.Time, usageDays)
	totals := make(map[time.Time]int, usageDays)
	for i := range days {
		days[i] = today.AddDate(0, 0, i-(usageDays-1))
		totals[days[i]] = 0
	}
	most := 0
	for _, e := range entries {
		day := startOfDay(e.UpdatedAt)
		if _, ok := totals[day]; ok {
			totals[day] += e.Turns
			most = max(most, totals[day])
		}
	}
	if most == 0 {
		return ""
	}
	barWidth := max(8, min(40, c.env.Width-16))
	lines := []string{c.paint(ansiBold, fmt.Sprintf("turns per day %s last %d days", c.glyph.middot, usageDays))}
	for _, day := range days {
		n := totals[day]
		filled := n * barWidth / most
		if n > 0 && filled == 0 {
			filled = 1
		}
		bar := strings.Repeat(c.glyph.bar, filled) + c.paint(ansiDim, strings.Repeat(c.glyph.track, barWidth-filled))
		lines = append(lines, fmt.Sprintf("  %s %s %d", padRight(day.Format("Jan 2"), 6), bar, n))
	}
	return strings.Join(lines, "\n")
}

// renderReplay is a stored conversation read back: a rule between turns, a tool call as one line
// naming what it did, never the system prompt. lastTurns keeps only the most recent turns.
func (c *command) renderReplay(conv conversation, lastTurns int) string {
	width := c.env.Width
	rule := func(label string) string {
		head := strings.Repeat(c.glyph.rule, 2) + " " + label + " "
		return c.paint(ansiDim, head+strings.Repeat(c.glyph.rule, max(0, width-len([]rune(head)))))
	}
	title := conv.Title
	if title == "" {
		title = conv.ID
	}
	out := []string{
		c.paint(ansiBold, title),
		"  " + c.paint(ansiDim, fmt.Sprintf("%s %s %s %s %s", conv.ID, c.glyph.middot, turnsLabel(conv.Turns), c.glyph.middot, relativeTime(conv.UpdatedAt, c.env.Now()))),
	}
	// Turn boundaries are the person's messages, so "the last 3 turns" is three exchanges.
	var boundaries []int
	for i, m := range conv.messages {
		if m.role == "user" && !m.internal {
			boundaries = append(boundaries, i)
		}
	}
	from, turn := 0, 0
	if lastTurns > 0 && len(boundaries) > lastTurns {
		from = boundaries[len(boundaries)-lastTurns]
		turn = len(boundaries) - lastTurns
		out = append(out, "  "+c.paint(ansiDim, strings.Repeat(c.glyph.middot, 3)+" earlier turns omitted"))
	}
	var markdown *render.Markdown
	if c.color {
		if th, ok := theme.Load(theme.DefaultName); ok {
			markdown = render.NewMarkdown(th)
		}
	}
	for _, m := range conv.messages[from:] {
		if m.role == "system" || m.internal || m.role == "tool" {
			continue
		}
		if m.role == "user" {
			turn++
			out = append(out, rule(fmt.Sprintf("turn %d", turn)))
			for _, line := range strings.Split(m.text, "\n") {
				out = append(out, "  "+c.paint(ansiCyan, c.glyph.prompt)+" "+c.paint(ansiBold, line))
			}
			continue
		}
		for _, call := range m.calls {
			var args map[string]any
			_ = json.Unmarshal(call.args, &args)
			line := "  " + c.paint(ansiDim, c.glyph.check) + " " + c.paint(ansiCyan, call.name)
			if detail := render.DescribeToolCall(call.name, args); detail != "" {
				line += c.paint(ansiDim, "  "+clip(strings.Join(strings.Fields(detail), " "), max(8, width-24), c.glyph.ellipsis))
			}
			out = append(out, line)
		}
		if text := strings.TrimSpace(m.text); text != "" {
			out = append(out, "  "+c.paint(ansiBold, "Friday"))
			if markdown != nil {
				out = append(out, strings.TrimRight(markdown.Render(text, width), "\n"))
			} else {
				out = append(out, text)
			}
		}
	}
	out = append(out, rule("end of session"))
	return strings.Join(out, "\n")
}
