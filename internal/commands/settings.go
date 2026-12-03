package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/chrisnkuno/friday-cli/internal/core/llm"
	"github.com/chrisnkuno/friday-cli/internal/core/settings"
	"github.com/chrisnkuno/friday-cli/internal/theme"
)

// `friday settings` is the Settings list as a menu, outside any session (ui/settings-menu.ts):
// every setting under its heading with its value beside it, a secret masked; Enter edits one — a
// picker when the answers are a fixed set, a line to type otherwise, hidden for a secret; Esc
// leaves and saves; Ctrl+C leaves and saves nothing. What a value may be, how a secret is shown
// and where it is kept are internal/core/settings', the same list the interface's Settings app
// draws. Edits are held in the menu and written once, on the way out, in one replace of the file.

// modelFetchTimeout bounds asking a provider for its models when a model field is opened.
const modelFetchTimeout = 6 * time.Second

type editorScreen int

const (
	screenList editorScreen = iota
	screenPick
	screenEdit
)

// pickItem is one row of a picker.
type pickItem struct {
	value, label, note string
	clear              bool // "Clear this setting"
	typed              bool // "Type a value": opens the line editor instead
}

// modelsMsg is a provider's own list of models arriving, for the model field that asked.
type modelsMsg struct {
	key    string
	models []string
}

// settingsEditor is the menu as a Bubble Tea model. It never touches the disk: it starts from
// the stored values and ends with the changes, which runSettings saves.
type settingsEditor struct {
	fields  []settings.Field
	values  map[string]string // every setting's value as the menu stands
	changed map[string]bool
	// environment is what the process environment sets, which wins over a saved value.
	environment func(key string) string
	// models asks a provider for its models with the menu's values as they stand (so a key
	// pasted a moment ago is the key it asks with); nil never asks.
	models func(provider string, values map[string]string) []string

	glyph         glyphs
	color         bool
	width, height int

	screen editorScreen
	cursor int
	filter string

	field      settings.Field
	items      []pickItem
	pickCursor int
	pickFilter string
	input      []rune

	status    string
	done      bool
	cancelled bool
}

func newSettingsEditor(stored map[string]string, environment func(string) string, glyph glyphs, color bool) *settingsEditor {
	values := make(map[string]string, len(stored))
	for k, v := range stored {
		values[k] = v
	}
	if environment == nil {
		environment = func(string) string { return "" }
	}
	return &settingsEditor{
		fields: settings.Fields, values: values, changed: map[string]bool{}, environment: environment,
		glyph: glyph, color: color, width: 80, height: 24,
	}
}

func (m *settingsEditor) Init() tea.Cmd { return nil }

func (m *settingsEditor) paint(code, text string) string {
	if !m.color || text == "" {
		return text
	}
	return code + text + ansiReset
}

// shown is a setting's value as the menu may print it: a secret is only ever its mask.
func (m *settingsEditor) shown(field settings.Field) string {
	value := m.values[field.Key]
	if field.Secret {
		return settings.Mask(value)
	}
	if value == "" {
		return "not set"
	}
	return value
}

// visible are the fields the filter keeps, in the list's order.
func (m *settingsEditor) visible() []settings.Field {
	needle := strings.ToLower(strings.TrimSpace(m.filter))
	if needle == "" {
		return m.fields
	}
	var out []settings.Field
	for _, f := range m.fields {
		if strings.Contains(strings.ToLower(f.Label+" "+f.Key+" "+sectionName(f.Key)), needle) {
			out = append(out, f)
		}
	}
	return out
}

func sectionName(key string) string {
	if section := settings.SectionOf(key); section != "" {
		return section
	}
	return "General"
}

// modelFieldProvider is the provider whose models a field chooses among (MODEL_FIELD_PROVIDER).
func modelFieldProvider(key string) (llm.Provider, bool) {
	prefix, ok := strings.CutSuffix(key, "_MODEL")
	if !ok {
		return llm.Provider{}, false
	}
	for _, p := range llm.Providers {
		if p.Prefix() == prefix {
			return p, true
		}
	}
	return llm.Provider{}, false
}

func (m *settingsEditor) choicesFor(field settings.Field) []pickItem {
	var items []pickItem
	current := m.values[field.Key]
	add := func(value, label, note string) {
		if value == current {
			note = strings.TrimSpace("current " + note)
		}
		items = append(items, pickItem{value: value, label: label, note: note})
	}
	switch {
	case field.Themes:
		for _, name := range theme.Names() {
			add(name, name, "")
		}
	case len(field.Choices) > 0:
		for _, choice := range field.Choices {
			add(choice.Value, choice.Label, "")
		}
	default:
		provider, ok := modelFieldProvider(field.Key)
		if !ok {
			return nil
		}
		for _, model := range llm.KnownModels(provider) {
			add(model, model, modelNote(provider, model))
		}
		items = append(items, pickItem{label: "Type a model id", typed: true})
	}
	return append(items, pickItem{label: "Clear this setting", clear: true})
}

func modelNote(provider llm.Provider, model string) string {
	if prices, ok := llm.CatalogPrices(provider.ID, model, llm.Today()); ok {
		return llm.DescribePrice(prices, true)
	}
	return "no published rate — costs will show as unknown"
}

func (m *settingsEditor) visibleItems() []pickItem {
	needle := strings.ToLower(strings.TrimSpace(m.pickFilter))
	if needle == "" {
		return m.items
	}
	var out []pickItem
	for _, item := range m.items {
		if item.clear || item.typed || strings.Contains(strings.ToLower(item.label+" "+item.value), needle) {
			out = append(out, item)
		}
	}
	return out
}

// open starts editing a field: a picker when there is something to pick from, a line otherwise.
func (m *settingsEditor) open(field settings.Field) tea.Cmd {
	m.field, m.status = field, ""
	m.items = m.choicesFor(field)
	if len(m.items) == 0 {
		m.screen, m.input = screenEdit, nil
		return nil
	}
	m.screen, m.pickFilter, m.pickCursor = screenPick, "", 0
	for i, item := range m.items {
		if !item.clear && !item.typed && item.value == m.values[field.Key] {
			m.pickCursor = i
		}
	}
	provider, isModel := modelFieldProvider(field.Key)
	if !isModel || m.models == nil || field.Themes || len(field.Choices) > 0 {
		return nil
	}
	// The provider is asked now, with the menu's values, and its answer joins the list when it
	// comes: opening the menu never waits on the network, only this field does, and only briefly.
	values := make(map[string]string, len(m.values))
	for k, v := range m.values {
		values[k] = v
	}
	ask, key := m.models, field.Key
	return func() tea.Msg { return modelsMsg{key: key, models: ask(provider.ID, values)} }
}

// set stores a value in the menu after the Settings list has checked it; refusal is why not.
func (m *settingsEditor) set(field settings.Field, raw string) (refusal string) {
	value, refusal := settings.Validate(field.Key, raw)
	if refusal != "" {
		return refusal
	}
	m.values[field.Key] = value
	m.changed[field.Key] = true
	m.status = field.Label + " saved in this menu."
	return ""
}

func (m *settingsEditor) clear(field settings.Field) {
	delete(m.values, field.Key)
	m.changed[field.Key] = true
	m.status = field.Label + " cleared."
}

func (m *settingsEditor) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(20, msg.Width), max(8, msg.Height)
	case modelsMsg:
		if m.screen == screenPick && m.field.Key == msg.key {
			m.mergeModels(msg.models)
		}
	case tea.PasteMsg:
		text := strings.Join(strings.Fields(msg.Content), " ")
		switch m.screen {
		case screenEdit:
			m.input = append(m.input, []rune(strings.TrimSpace(msg.Content))...)
		case screenPick:
			m.pickFilter += text
			m.pickCursor = 0
		default:
			m.filter += text
			m.cursor = 0
		}
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			m.cancelled = true
			return m, tea.Quit
		}
		switch m.screen {
		case screenPick:
			return m, m.pickKey(msg)
		case screenEdit:
			m.editKey(msg)
		default:
			return m, m.listKey(msg)
		}
	}
	return m, nil
}

func (m *settingsEditor) mergeModels(models []string) {
	provider, _ := modelFieldProvider(m.field.Key)
	selected := ""
	if items := m.visibleItems(); m.pickCursor < len(items) {
		selected = items[m.pickCursor].label
	}
	var merged []pickItem
	var tail []pickItem
	have := map[string]bool{}
	for _, item := range m.items {
		if item.clear || item.typed {
			tail = append(tail, item)
			continue
		}
		have[item.value] = true
		merged = append(merged, item)
	}
	for _, model := range models {
		if model == "" || have[model] {
			continue
		}
		have[model] = true
		note := modelNote(provider, model)
		if model == m.values[m.field.Key] {
			note = "current " + note
		}
		merged = append(merged, pickItem{value: model, label: model, note: note})
	}
	m.items = append(merged, tail...)
	for i, item := range m.visibleItems() {
		if item.label == selected {
			m.pickCursor = i
		}
	}
}

// move steps a cursor within n rows.
func move(cursor, n int, key string, page int) int {
	switch key {
	case "up", "shift+tab":
		cursor--
	case "down", "tab":
		cursor++
	case "pgup":
		cursor -= page
	case "pgdown":
		cursor += page
	case "home":
		cursor = 0
	case "end":
		cursor = n - 1
	}
	return max(0, min(cursor, n-1))
}

func isMove(key string) bool {
	return slices.Contains([]string{"up", "down", "pgup", "pgdown", "home", "end", "tab", "shift+tab"}, key)
}

func (m *settingsEditor) page() int { return max(1, m.height-6) }

func (m *settingsEditor) listKey(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	rows := m.visible()
	switch {
	case isMove(key):
		m.cursor = move(m.cursor, len(rows), key, m.page())
	case key == "enter":
		if m.cursor < len(rows) {
			return m.open(rows[m.cursor])
		}
	case key == "esc":
		// With a filter typed, Esc takes the filter away first; otherwise it is "I'm done", and
		// what is done is kept — the legend says so, because Esc elsewhere means "throw it away".
		if m.filter != "" {
			m.filter, m.cursor = "", 0
			return nil
		}
		m.done = true
		return tea.Quit
	case key == "ctrl+s":
		m.done = true
		return tea.Quit
	case key == "backspace":
		if r := []rune(m.filter); len(r) > 0 {
			m.filter, m.cursor = string(r[:len(r)-1]), 0
		}
	case msg.Text != "":
		m.filter += msg.Text
		m.cursor = 0
	}
	return nil
}

func (m *settingsEditor) pickKey(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	items := m.visibleItems()
	switch {
	case isMove(key):
		m.pickCursor = move(m.pickCursor, len(items), key, m.page())
	case key == "esc":
		m.status = m.field.Label + " unchanged."
		m.screen = screenList
	case key == "enter":
		if m.pickCursor >= len(items) {
			return nil
		}
		switch item := items[m.pickCursor]; {
		case item.typed:
			m.screen, m.input, m.status = screenEdit, nil, ""
		case item.clear:
			m.clear(m.field)
			m.screen = screenList
		default:
			if refusal := m.set(m.field, item.value); refusal != "" {
				m.status = refusal
				return nil
			}
			m.screen = screenList
		}
	case key == "backspace":
		if r := []rune(m.pickFilter); len(r) > 0 {
			m.pickFilter, m.pickCursor = string(r[:len(r)-1]), 0
		}
	case msg.Text != "":
		m.pickFilter += msg.Text
		m.pickCursor = 0
	}
	return nil
}

func (m *settingsEditor) editKey(msg tea.KeyPressMsg) {
	switch key := msg.String(); {
	case key == "esc":
		m.status = m.field.Label + " unchanged."
		m.screen = screenList
	case key == "enter":
		raw := strings.TrimSpace(string(m.input))
		if raw == "-" {
			m.clear(m.field)
			m.screen = screenList
			return
		}
		if refusal := m.set(m.field, raw); refusal != "" {
			m.status = refusal
			return
		}
		m.input, m.screen = nil, screenList
	case key == "backspace":
		if len(m.input) > 0 {
			m.input = m.input[:len(m.input)-1]
		}
	case key == "ctrl+u":
		m.input = nil
	case msg.Text != "":
		m.input = append(m.input, []rune(msg.Text)...)
	}
}

// window is the slice of n rows to draw so the cursor stays on screen.
func window(cursor, n, rows int) (from, to int) {
	if n <= rows {
		return 0, n
	}
	from = max(0, min(cursor-rows/2, n-rows))
	return from, from + rows
}

func (m *settingsEditor) View() tea.View {
	var lines []string
	switch m.screen {
	case screenPick:
		lines = m.viewPick()
	case screenEdit:
		lines = m.viewEdit()
	default:
		lines = m.viewList()
	}
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, m.width, m.glyph.ellipsis)
	}
	view := tea.NewView(strings.Join(lines, "\n"))
	view.AltScreen = true
	return view
}

func (m *settingsEditor) viewList() []string {
	rows := m.visible()
	lines := []string{m.paint(ansiBold, "Friday settings")}
	if m.filter != "" {
		lines = append(lines, "  filter: "+m.filter)
	}
	from, to := window(m.cursor, len(rows), max(3, m.height-6))
	lastSection := ""
	for i := from; i < to; i++ {
		field := rows[i]
		if section := sectionName(field.Key); section != lastSection {
			lines = append(lines, m.paint(ansiDim, "  "+section))
			lastSection = section
		}
		mark := " "
		if i == m.cursor {
			mark = m.paint(ansiCyan, m.glyph.prompt)
		}
		value := m.shown(field)
		if m.changed[field.Key] {
			value += " (changed)"
		}
		if env := m.environment(field.Key); env != "" && env != m.values[field.Key] {
			value += " (the environment sets this, and wins)"
		}
		label := field.Label
		if i == m.cursor {
			label = m.paint(ansiBold, label)
		}
		lines = append(lines, fmt.Sprintf("  %s %s: %s", mark, label, m.paint(ansiDim, value)))
	}
	if len(rows) == 0 {
		lines = append(lines, m.paint(ansiDim, "  no setting matches"))
	}
	lines = append(lines, "")
	if m.status != "" {
		lines = append(lines, "  "+m.status)
	}
	arrows := "↑↓"
	if m.glyph == asciiGlyphs {
		arrows = "up/down"
	}
	return append(lines, m.paint(ansiDim, fmt.Sprintf("  %s move %s type to filter %s Enter edit %s Esc done (saves) %s Ctrl+C cancel", arrows, m.glyph.middot, m.glyph.middot, m.glyph.middot, m.glyph.middot)))
}

func (m *settingsEditor) viewPick() []string {
	items := m.visibleItems()
	lines := []string{m.paint(ansiBold, m.field.Label), "  now: " + m.paint(ansiDim, m.shown(m.field))}
	if m.pickFilter != "" {
		lines = append(lines, "  filter: "+m.pickFilter)
	}
	from, to := window(m.pickCursor, len(items), max(3, m.height-7))
	for i := from; i < to; i++ {
		item := items[i]
		mark := " "
		if i == m.pickCursor {
			mark = m.paint(ansiCyan, m.glyph.prompt)
		}
		line := "  " + mark + " " + item.label
		if item.note != "" {
			line += "  " + m.paint(ansiDim, item.note)
		}
		lines = append(lines, line)
	}
	lines = append(lines, "")
	if m.status != "" {
		lines = append(lines, "  "+m.status)
	}
	return append(lines, m.paint(ansiDim, fmt.Sprintf("  Enter choose %s type to filter %s Esc keeps it as it is", m.glyph.middot, m.glyph.middot)))
}

func (m *settingsEditor) viewEdit() []string {
	lines := []string{m.paint(ansiBold, m.field.Label), "  now: " + m.paint(ansiDim, m.shown(m.field))}
	typed := string(m.input)
	hint := "- clears; Esc keeps"
	if m.field.Secret {
		// What is typed or pasted into a secret is never drawn, only how much of it there is.
		typed = strings.Repeat("*", len(m.input))
		hint = "paste hidden; - clears; Esc keeps"
	}
	lines = append(lines, "  "+m.paint(ansiCyan, m.glyph.prompt)+" "+typed+"_", "")
	if m.status != "" {
		lines = append(lines, "  "+m.status)
	}
	return append(lines, m.paint(ansiDim, "  Enter saves in this menu ("+hint+")"))
}

// changes are the menu's edits: the keys touched, each with its new value ("" for cleared).
func (m *settingsEditor) changes() map[string]string {
	out := make(map[string]string, len(m.changed))
	for key := range m.changed {
		out[key] = m.values[key]
	}
	return out
}

// settingsFileProblem is why settings.json cannot be edited, or "" when it can: absent is fine
// (nothing saved yet), anything unreadable or not a JSON object is not. A file that cannot be
// read is never replaced, so the menu refuses before anyone types a key into it.
func settingsFileProblem(dir string) string {
	data, err := os.ReadFile(settings.File(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err == nil {
		var object map[string]any
		err = json.Unmarshal(data, &object)
	}
	if err != nil {
		return "Could not read " + settings.File(dir) + " (" + err.Error() + "). Fix or remove it, then try again; nothing was saved."
	}
	return ""
}

// saveSettingsChanges writes the menu's edits over what is stored, in one read and one replace.
func saveSettingsChanges(dir string, changes map[string]string) (file string, err error) {
	file, refusal, err := settings.Update(dir, func(stored map[string]string) string {
		for key, value := range changes {
			if value == "" {
				delete(stored, key)
			} else {
				stored[key] = value
			}
		}
		return ""
	})
	if err == nil && refusal != "" {
		err = errors.New(refusal)
	}
	return file, err
}

// httpGetter is an llm.Getter over the caller's client, never following a redirect off the host
// it asked: the request carries a key.
func httpGetter(client *http.Client) llm.Getter {
	client = probeClient(client)
	return func(ctx context.Context, url string, headers map[string]string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("User-Agent", llm.UserAgent)
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		return resp.StatusCode, body, err
	}
}

func (c *command) runSettings(ctx context.Context) int {
	if !c.env.Terminal {
		c.errf("Friday settings needs an interactive terminal. Environment variables remain supported for automation.\n")
		return ExitFailed
	}
	dir := c.env.ConfigDir
	if problem := settingsFileProblem(dir); problem != "" {
		c.errf("%s\n", problem)
		return ExitFailed
	}
	// What the process environment sets — not settings.json — is what overrides a saved value.
	shell := llm.LoadEnv("", c.env.Environ)
	editor := newSettingsEditor(settings.Load(dir), shell.Get, c.glyph, c.color)
	editor.width = c.env.Width
	get := httpGetter(c.env.HTTP)
	editor.models = func(provider string, values map[string]string) []string {
		// The menu's values over the environment: a key pasted a moment ago is the key asked with.
		vars := llm.Env{}
		for k, v := range c.vars {
			vars[k] = v
		}
		for k, v := range values {
			vars[k] = v
		}
		return llm.FetchProviderModels(ctx, provider, vars, get, modelFetchTimeout).Models
	}

	run := c.env.RunEditor
	if run == nil {
		run = func(ctx context.Context, model tea.Model) (tea.Model, error) {
			return tea.NewProgram(model, tea.WithContext(ctx), tea.WithInput(c.env.Stdin), tea.WithOutput(c.env.Stdout)).Run()
		}
	}
	final, err := run(ctx, editor)
	if ended, ok := final.(*settingsEditor); ok && ended != nil {
		editor = ended
	}
	if editor.cancelled || errors.Is(err, tea.ErrInterrupted) || errors.Is(err, tea.ErrProgramKilled) {
		c.outf("%s\n", c.paint(ansiDim, "Settings cancelled — no changes were saved."))
		return ExitOK
	}
	if err != nil {
		c.errf("The settings menu could not run: %v\nNothing was saved.\n", err)
		return ExitFailed
	}
	file, err := saveSettingsChanges(dir, editor.changes())
	if err != nil {
		c.errf("Could not save settings: %v\nNothing was saved.\n", err)
		return ExitFailed
	}
	c.outf("Settings saved to %s. Environment variables override saved values.\n", file)
	return ExitOK
}
