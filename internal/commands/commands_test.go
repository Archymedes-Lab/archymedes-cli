package commands

import (
	"context"
	"testing"
)

// Run must leave alone every line that is not one of its commands, and print nothing for it.
func TestRunLeavesOtherCommandLinesAlone(t *testing.T) {
	lines := [][]string{
		{},
		{"fix the failing test"},
		{"--plan", "explain this"},
		{"acp"},
		{"--acp", "--doctor"},
		{"login"}, {"logout"}, {"account"}, {"keys"}, {"outcomes", "status"}, {"bridge"},
		{"--help"}, {"doctor", "--help"}, {"-h", "--sessions"},
		{"--version"}, {"update", "-v"},
		{"--json", "do it"},
		{"--", "--doctor"},
		{"--not-a-flag", "words"},
	}
	for _, argv := range lines {
		w := newWorld(t)
		code, handled := Run(context.Background(), argv, w.env)
		if handled || code != 0 {
			t.Errorf("Run(%q) = %d, handled %v; want 0, not handled", argv, code, handled)
		}
		if w.out() != "" || w.err() != "" {
			t.Errorf("Run(%q) printed %q / %q for a line that is not its own", argv, w.out(), w.err())
		}
		if Claims(argv, false) {
			t.Errorf("Claims(%q) = true", argv)
		}
	}
}

func TestClaimsEveryDocumentedShape(t *testing.T) {
	lines := [][]string{
		{"update"}, {"update", "--check"}, {"update", "--yes", "--package-manager", "pnpm"}, {"--update"}, {"--check-update"},
		{"settings"}, {"--settings"},
		{"--providers"},
		{"doctor"}, {"doctor", "--report"}, {"--doctor"}, {"--doctor", "--report"},
		{"--sessions"}, {"-C", "/tmp/x", "--sessions"},
		{"history"}, {"history", "list"}, {"history", "search", "money", "test"}, {"history", "status"},
		{"history", "20260808T001720Z-2ubjpz"}, {"history", "delete", "20260808T001720Z-2ubjpz"}, {"history", "resume"},
		{"--estimate", "fix", "it"}, {"--plan", "--estimate", "fix it"},
	}
	for _, argv := range lines {
		if !Claims(argv, false) {
			t.Errorf("Claims(%q, no terminal) = false", argv)
		}
	}
}

func TestParseFollowsTheTypeScriptOrderWhenSeveralAreNamed(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"--sessions", "--doctor", "--providers", "--settings", "--update"}, "update"},
		{[]string{"--sessions", "--doctor", "--providers", "--settings"}, "settings"},
		{[]string{"--sessions", "--doctor", "--providers"}, "providers"},
		{[]string{"--sessions", "--doctor"}, "doctor"},
		{[]string{"history", "--sessions"}, "sessions"},
		{[]string{"--estimate", "--sessions", "x"}, "sessions"},
		{[]string{"history", "search", "x"}, "history"},
		{[]string{"--estimate", "x"}, "estimate"},
		{[]string{"doctor", "--check-update"}, "update"},
	}
	for _, c := range cases {
		if got := parse(c.argv).command; got != c.want {
			t.Errorf("parse(%q).command = %q, want %q", c.argv, got, c.want)
		}
	}
}

func TestAFlagsValueIsNeverReadAsAWord(t *testing.T) {
	inv := parse([]string{"--estimate", "--provider", "openai", "--model=gpt-x", "--cwd", "/work", "--theme", "chalkboard", "--slow", "strict", "--sandbox", "docker", "--currency", "eur", "--budget", "5", "--language", "fr", "rename", "one", "file"})
	if got := inv.words; len(got) != 3 || got[0] != "rename" || got[2] != "file" {
		t.Fatalf("words = %q, want the request only", got)
	}
	if inv.provider != "openai" || inv.model != "gpt-x" || inv.cwd != "/work" || inv.currency != "EUR" || !inv.budget {
		t.Errorf("flags read wrongly: %+v", inv)
	}
}

func TestAnUnknownFlagIsAUsageError(t *testing.T) {
	w := newWorld(t)
	if code := w.run("doctor", "--reprot"); code != ExitUsage {
		t.Fatalf("exit %d, want %d", code, ExitUsage)
	}
	mustContain(t, w.err(), "Unknown flag --reprot")
	if w.out() != "" {
		t.Errorf("stdout should be empty, got %q", w.out())
	}
}

// --check, --yes and --report belong to their own commands; anywhere else they are unknown.
func TestSubcommandFlagsAreNotAcceptedElsewhere(t *testing.T) {
	for _, argv := range [][]string{{"doctor", "--check"}, {"doctor", "--yes"}, {"--sessions", "--report"}, {"history", "--package-manager"}} {
		inv := parse(argv)
		if argv[0] == "history" {
			if inv.usage != "" {
				t.Errorf("history keeps dash words as text, got usage %q", inv.usage)
			}
			continue
		}
		if inv.usage == "" {
			t.Errorf("parse(%q) accepted a flag that is not this command's", argv)
		}
	}
}

func TestMinusMinusEndsTheFlags(t *testing.T) {
	inv := parse([]string{"--estimate", "--", "--5", "stars"})
	if inv.usage != "" || len(inv.words) != 2 || inv.words[0] != "--5" {
		t.Errorf("after --, everything is the request: %+v", inv)
	}
}

func TestCwdFlagMovesTheProject(t *testing.T) {
	w := newWorld(t)
	other := t.TempDir()
	writeTS(t, other, sessionID(1), "elsewhere", fixedNow)
	if code := w.run("--cwd", other, "--sessions"); code != ExitOK {
		t.Fatalf("exit %d: %s", code, w.err())
	}
	mustContain(t, w.out(), "elsewhere")
}
