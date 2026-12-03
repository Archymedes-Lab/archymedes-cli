// Package commands is the modes of `friday` that print and exit without opening a session:
// `settings`, `history`, `doctor`, `update`, and the flags `--settings`, `--sessions`,
// `--providers`, `--doctor`, `--update`, `--check-update` and `--estimate`. They are the Go port
// of what packages/friday-cli/src/cli/startup-commands.ts runs (runMaintenanceFlag), so the Go
// binary no longer needs the TypeScript agent for them.
//
// One entry point, Run, takes the command line and an Env that carries everything the outside
// world is: the streams, the folders, the environment, the clock and the network. Nothing here
// reads os.Stdin, os.Getenv, the real home directory or http.DefaultClient on its own, so every
// behaviour is a test over temp folders and httptest.
//
// # The command lines Run claims
//
// Run answers handled=true for these shapes and handled=false for everything else:
//
//	friday update [--check] [--yes] [--package-manager npm|pnpm|yarn|bun]
//	friday --update [--yes] [--package-manager <m>]        the same as `friday update`
//	friday --check-update                                  the same as `friday update --check`
//	friday settings | friday --settings                    the interactive editor (needs a terminal)
//	friday --providers                                     the provider report
//	friday doctor [--report] | friday --doctor [--report]  the connectivity check
//	friday --sessions                                      the 20 newest sessions of this project
//	friday history [list]                                  the 30 newest, with turns per day
//	friday history search|find <words…>
//	friday history status|doctor
//	friday history <id> [turns]                            read one back (its last N turns)
//	friday history delete|remove|rm <id>
//	friday history resume|open [id|latest]                 without a terminal: says to use --resume
//	friday --estimate [--plan|--defender|…] <request…>     a token and cost forecast, no model call
//
// When several are on one line the order is the TypeScript one: update, settings, providers,
// doctor, sessions, history, estimate. The flags a session takes (--cwd/-C, --provider, --model,
// --plan, --currency, --ascii, --profile, …) are accepted beside any of them, and a flag nobody
// knows is a usage error (exit 2) — except after `history`, where a dash word is search text.
//
// Run answers handled=false, and prints nothing, for: an empty line or a plain request; `acp` or
// `--acp` anywhere (the protocol comes first); `--help`, `-h`, `--version`, `-v` anywhere (the
// caller prints those); the subcommands that are not these (`login`, `logout`, `account`, `keys`,
// `outcomes`, `bridge`); and `friday history resume [id]` in a terminal, which is a session to
// open — HistoryResume says which.
//
// # Exit codes
//
// 0 done; 1 the command ran and found something wrong (a required doctor check failed, an update
// could not be checked or installed, settings without a terminal, nothing configured for
// --estimate); 2 the command line itself was wrong (cli/exit-codes.ts: usage).
package commands

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/chrisnkuno/friday-cli/internal/core/llm"
	"github.com/chrisnkuno/friday-cli/internal/core/update"
)

// Exit codes, as cli/exit-codes.ts numbers them.
const (
	ExitOK     = 0
	ExitFailed = 1
	ExitUsage  = 2
)

// Env is the world one command runs in. The zero value of every optional field is the real thing.
type Env struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	// Cwd is the project folder (after -C/--cwd, which Run also reads from argv).
	Cwd string
	// ConfigDir holds settings.json, models.json and update-check.json (internal/config.Default()).
	ConfigDir string
	// Version is the running build's version ("dev" for a local build).
	Version string
	// Environ is the process environment as "KEY=value" pairs; settings.json is read under it.
	Environ []string
	// Terminal is whether both stdin and stdout are terminals: someone can answer a question.
	Terminal bool
	// Width is the terminal's width in columns; 0 means 80.
	Width int

	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// HTTP makes every request doctor and the settings editor make; nil is a plain client.
	HTTP *http.Client
	// FXEndpoints are the exchange-rate hosts doctor probes; nil is the two the product uses.
	FXEndpoints []string

	// FetchLatest and Install are the updater's two actions; nil is update.FetchLatest and
	// update.Install. FetchLatest reads ARCHYMEDES_UPDATE_REGISTRY, so a test may also point the
	// real one at an httptest server on 127.0.0.1.
	FetchLatest func(ctx context.Context, get func(string) string, pkg string) (string, error)
	Install     func(ctx context.Context, get func(string) string, pkg, version string) bool
	// Executable is this program's path, a clue to which package manager installed it.
	Executable string

	// LookPath finds a program (Claude Code, Codex) for the provider report; nil is exec.LookPath.
	LookPath func(name string) (string, error)

	// RequestSize says how large the first request of a turn would be, in tokens, for --estimate.
	// Only the engine can assemble that (system prompt, tools, project instructions), so the caller
	// passes it in; nil uses the documented sizes and says the figure is approximate.
	RequestSize func(ctx context.Context, request EstimateRequest) (inputTokens int, err error)

	// RunEditor runs the settings editor's program; nil runs it on Stdin and Stdout. Tests pass a
	// function that drives the model with key messages.
	RunEditor func(ctx context.Context, model tea.Model) (tea.Model, error)

	// GOOS and GOARCH name the platform in the doctor report; empty is this build's.
	GOOS, GOARCH string
}

// invocation is one command line, read.
type invocation struct {
	command string // update, settings, providers, doctor, sessions, history, estimate
	words   []string

	cwd, profile             string
	provider, model, mode    string
	currency                 string
	budget                   bool
	check, yes               bool
	packageManager           string
	hasPackageManager        bool
	report                   bool
	ascii                    bool
	notMine                  bool
	usage                    string
	settings, providers      bool
	doctor, sessions, update bool
	estimate                 bool
}

var (
	sessionIDPattern = regexp.MustCompile(`^\d{8}T\d{6}Z-[a-z0-9]{6}$`)
	themeWord        = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	paceWords        = []string{"on", "gentle", "slow", "strict", "very", "max", "off", "none", "full"}

	// plainFlags are a session's switches that take no value; they are accepted and, apart from the
	// mode, mean nothing to a command that opens no session.
	plainFlags = []string{"--free", "--allow-sensitive", "--json", "--headless", "--print", "--pin", "--no-pin", "--no-mouse", "--upload"}
	// valueFlags always take the next argument (or `--flag=value`).
	valueFlags = []string{"--layout", "--image", "--sandbox-minutes", "--docker-image", "--location", "--country", "--language", "--lang", "--engine", "--agent"}
	// mySubcommands are the first words this package answers to.
	mySubcommands = []string{"update", "settings", "history", "doctor"}
)

// parse reads argv the way parseArgs in cli/args.ts does, for the flags these commands read.
func parse(argv []string) invocation {
	inv := invocation{mode: "build"}
	if len(argv) == 0 {
		inv.notMine = true
		return inv
	}
	sub := ""
	if slices.Contains(mySubcommands, argv[0]) {
		sub = argv[0]
	}
	if argv[0] == "acp" {
		inv.notMine = true
		return inv
	}
	history := sub == "history"
	updateAsked := sub == "update"
	doctorAsked := sub == "doctor"
	for _, arg := range argv {
		if arg == "--" {
			break
		}
		switch arg {
		case "--update", "--check-update":
			updateAsked = true
		case "--doctor":
			doctorAsked = true
		}
	}
	start := 0
	if sub != "" {
		start = 1
	}
	for i := start; i < len(argv); i++ {
		arg := argv[i]
		next, hasNext := "", i+1 < len(argv)
		if hasNext {
			next = argv[i+1]
		}
		name, inline, hasInline := strings.Cut(arg, "=")
		if !strings.HasPrefix(arg, "--") {
			name, hasInline = arg, false
		}
		value := func() string {
			if hasInline {
				return inline
			}
			if hasNext {
				i++
				return next
			}
			return ""
		}
		switch {
		case arg == "--":
			inv.words = append(inv.words, argv[i+1:]...)
			i = len(argv)
		case arg == "--help" || arg == "-h" || arg == "--version" || arg == "-v" || arg == "--acp":
			inv.notMine = true
			return inv
		case arg == "--plan" || arg == "-p":
			inv.mode = "plan"
		case arg == "--auto" || arg == "-y":
			inv.mode = "auto"
		case arg == "--build":
			inv.mode = "build"
		case arg == "--defender":
			inv.mode = "defender"
		case arg == "--ascii" || arg == "--no-unicode":
			inv.ascii = true
		case arg == "--settings":
			inv.settings = true
		case arg == "--estimate":
			inv.estimate = true
		case arg == "--sessions":
			inv.sessions = true
		case arg == "--providers":
			inv.providers = true
		case arg == "--doctor":
			inv.doctor = true
		case arg == "--update":
			inv.update = true
		case arg == "--check-update":
			inv.update, inv.check = true, true
		case arg == "--check" && updateAsked:
			inv.check = true
		case arg == "--yes" && updateAsked:
			inv.yes = true
		case name == "--package-manager" && updateAsked:
			inv.packageManager, inv.hasPackageManager = value(), true
		case arg == "--report" && doctorAsked:
			inv.report = true
		case name == "--cwd" || name == "-C":
			inv.cwd = value()
		case name == "--profile":
			inv.profile = value()
		case name == "--provider":
			inv.provider = value()
		case name == "--model":
			inv.model = value()
		case name == "--currency":
			inv.currency = strings.ToUpper(value())
		case name == "--budget" || name == "--max-rwf":
			inv.budget = strings.TrimSpace(value()) != ""
		case arg == "--theme":
			// A bare --theme takes the next word only when it looks like a theme name.
			if hasNext && !strings.HasPrefix(next, "-") && themeWord.MatchString(next) {
				i++
			}
		case name == "--theme":
		case arg == "--slow" || arg == "--pace":
			if hasNext && slices.Contains(paceWords, strings.ToLower(next)) {
				i++
			}
		case arg == "--sandbox":
			if next == "local" || next == "e2b" || next == "docker" {
				i++
			}
		case arg == "--resume":
			if next == "latest" || sessionIDPattern.MatchString(next) {
				i++
			}
		case slices.Contains(plainFlags, arg):
		case slices.Contains(valueFlags, name):
			_ = value()
		case strings.HasPrefix(arg, "-") && arg != "-" && !history:
			inv.usage = "Unknown flag " + arg + ". See friday --help, or put -- before a request that starts with a dash."
		default:
			inv.words = append(inv.words, arg)
		}
	}
	switch sub {
	case "update":
		inv.update = true
	case "settings":
		inv.settings = true
	case "doctor":
		inv.doctor = true
	}
	// The TypeScript order: update, settings, providers, doctor, sessions, history, then the
	// estimate, which is the last thing a one-shot run checks before it would call the model.
	switch {
	case inv.update:
		inv.command = "update"
	case inv.settings:
		inv.command = "settings"
	case inv.providers:
		inv.command = "providers"
	case inv.doctor:
		inv.command = "doctor"
	case inv.sessions:
		inv.command = "sessions"
	case history:
		inv.command = "history"
	case inv.estimate:
		inv.command = "estimate"
	default:
		inv.notMine = true
	}
	return inv
}

// Claims reports whether Run would handle argv, without running anything. terminal is whether
// someone is at the keyboard: `friday history resume` is a session to open there, and a message
// here otherwise.
func Claims(argv []string, terminal bool) bool {
	inv := parse(argv)
	if inv.notMine {
		return false
	}
	if inv.command == "history" && terminal {
		if cmd := parseHistory(inv.words); cmd.kind == "resume" {
			return false
		}
	}
	return true
}

// HistoryResume reads `friday history resume|open [id|latest]`: the session to continue ("latest"
// with pick set when none was named, which is the picker). ok is false for any other line. In a
// terminal Run leaves this shape to the caller, which opens the session.
func HistoryResume(argv []string) (id string, pick bool, ok bool) {
	inv := parse(argv)
	if inv.notMine || inv.command != "history" {
		return "", false, false
	}
	cmd := parseHistory(inv.words)
	if cmd.kind != "resume" {
		return "", false, false
	}
	if cmd.id == "" {
		return "latest", true, true
	}
	return cmd.id, false, true
}

// Run runs argv (without the program name) if it is one of this package's commands. handled is
// false when it is not, and then nothing was read or printed and code is 0: the caller carries on
// with whatever else the line could be. See the package comment for the shapes claimed.
func Run(ctx context.Context, argv []string, env Env) (code int, handled bool) {
	inv := parse(argv)
	if inv.notMine {
		return 0, false
	}
	c := newCommand(env, inv)
	if inv.command == "history" && c.env.Terminal {
		if cmd := parseHistory(inv.words); cmd.kind == "resume" {
			return 0, false
		}
	}
	if inv.usage != "" {
		fmt.Fprintln(c.env.Stderr, inv.usage)
		return ExitUsage, true
	}
	switch inv.command {
	case "update":
		return c.runUpdate(ctx), true
	case "settings":
		return c.runSettings(ctx), true
	case "providers":
		return c.runProviders(), true
	case "doctor":
		return c.runDoctor(ctx), true
	case "sessions":
		return c.runSessions(), true
	case "history":
		return c.runHistory(), true
	default:
		return c.runEstimate(ctx), true
	}
}

// command is one run: the Env with its defaults filled in, and the line it was given.
type command struct {
	env   Env
	inv   invocation
	vars  llm.Env
	color bool
	glyph glyphs
}

func newCommand(env Env, inv invocation) *command {
	if env.Stdin == nil {
		env.Stdin = strings.NewReader("")
	}
	if env.Stdout == nil {
		env.Stdout = io.Discard
	}
	if env.Stderr == nil {
		env.Stderr = io.Discard
	}
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.HTTP == nil {
		env.HTTP = &http.Client{}
	}
	if env.FetchLatest == nil {
		env.FetchLatest = update.FetchLatest
	}
	if env.Install == nil {
		env.Install = update.Install
	}
	if env.LookPath == nil {
		env.LookPath = exec.LookPath
	}
	if env.Width <= 0 {
		env.Width = 80
	}
	if env.GOOS == "" {
		env.GOOS = runtime.GOOS
	}
	if env.GOARCH == "" {
		env.GOARCH = runtime.GOARCH
	}
	if env.Version == "" {
		env.Version = "dev"
	}
	if inv.cwd != "" {
		if filepath.IsAbs(inv.cwd) || env.Cwd == "" {
			env.Cwd = inv.cwd
		} else {
			env.Cwd = filepath.Join(env.Cwd, inv.cwd)
		}
	}
	if abs, err := filepath.Abs(env.Cwd); err == nil && env.Cwd != "" {
		env.Cwd = abs
	}
	if inv.profile != "" {
		// For this run only, exactly as the session reads it.
		env.Environ = append(slices.Clone(env.Environ), "ARCHYMEDES_PROFILE="+inv.profile)
	}
	vars := llm.LoadEnv(env.ConfigDir, env.Environ)
	c := &command{env: env, inv: inv, vars: vars}
	c.color = env.Terminal && vars.Get("NO_COLOR") == "" && !strings.EqualFold(vars.Get("TERM"), "dumb")
	c.glyph = unicodeGlyphs
	if inv.ascii || strings.EqualFold(vars.Get("ARCHYMEDES_GLYPHS"), "ascii") {
		c.glyph = asciiGlyphs
	}
	return c
}

func (c *command) outf(format string, args ...any) { fmt.Fprintf(c.env.Stdout, format, args...) }
func (c *command) errf(format string, args ...any) { fmt.Fprintf(c.env.Stderr, format, args...) }

// glyphs are the few marks these commands draw, in Unicode or plain ASCII (--ascii).
type glyphs struct {
	check, cross, empty, middot, bar, track, rule, prompt, ellipsis string
}

var (
	unicodeGlyphs = glyphs{check: "✓", cross: "✗", empty: "○", middot: "·", bar: "█", track: "░", rule: "─", prompt: "›", ellipsis: "…"}
	asciiGlyphs   = glyphs{check: "+", cross: "x", empty: "o", middot: "-", bar: "#", track: ".", rule: "-", prompt: ">", ellipsis: "..."}
)

// ANSI colours, used only when stdout is a terminal that has not said NO_COLOR.
const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

func (c *command) paint(code, text string) string {
	if !c.color || text == "" {
		return text
	}
	return code + text + ansiReset
}

// clip shortens text to width runes, ending in an ellipsis when something was cut.
func clip(text string, width int, ellipsis string) string {
	runes := []rune(text)
	if width <= 0 {
		return ""
	}
	if len(runes) <= width {
		return text
	}
	cut := width - len([]rune(ellipsis))
	if cut <= 0 {
		return string(runes[:width])
	}
	return string(runes[:cut]) + ellipsis
}

func padRight(text string, width int) string {
	if n := len([]rune(text)); n < width {
		return text + strings.Repeat(" ", width-n)
	}
	return text
}
