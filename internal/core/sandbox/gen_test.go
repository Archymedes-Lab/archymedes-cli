package sandbox

import (
	"context"
	"math/rand"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The generators behind the invariant tests: commands and paths a hostile or careless caller
// might hand a provider. Each test seeds its own source, so a failure repeats.

var nastyArguments = []string{
	"", " ", "src", "hello world", "$(rm -rf /)", "`id`", "; rm -rf /", "a && b", "a | b", "> /etc/passwd",
	"it's", "''", `'"'"'`, `"quoted"`, `back\slash`, "new\nline", "tab\there", "*", "?", "~", "#comment", "!history",
	"$HOME", "${IFS}", "é", "日本語", "🙂", "\u202e", "..", "../..", "a/../b", "-", "--", "-n", "--flag=value",
	"/workspace", "/workspace/repo/src", "/etc/passwd", "/tmp/x", "/workspace-escape/x", "/workspace/../etc",
	"-c", "--exec", "-exec", "-delete", "--pre", "-e", "--eval", "-p", "--print",
	"nul\x00byte", "\x00", "\xff\xfe", "test", "run", "diff", "status", "clone", "install", "x",
}

var programs = []string{"bun", "npm", "git", "node", "python", "python3", "pytest", "uv", "cargo", "go", "rg", "ls", "pwd", "find", "bash", "sh", "rm", "", "ls ", "/bin/ls", "curl", "LS", "ls;id"}

var directories = []string{"", "", Root, "/workspace", "/workspace/a b", "/tmp", "/", "/workspace/../etc", "/workspace-escape", "relative", "/workspace/\x00"}

func randomText(r *rand.Rand, length int) string {
	alphabet := []rune("abc XYZ019'\"\\$`;|&<>(){}[]*?!~#\n\t-/.éß日🙂")
	var b strings.Builder
	for b.Len() < length {
		b.WriteRune(alphabet[r.Intn(len(alphabet))])
	}
	return b.String()
}

func randomArgument(r *rand.Rand) string {
	switch r.Intn(10) {
	case 0:
		return randomText(r, r.Intn(40))
	case 1:
		return strings.Repeat("x", 4000+r.Intn(200)) // around the length limit
	case 2:
		return "'" + randomText(r, r.Intn(10)) + "'"
	}
	return nastyArguments[r.Intn(len(nastyArguments))]
}

// randomCommand is any command at all. About half are built to be likely to pass the policy, so
// both sides of every invariant are exercised.
func randomCommand(r *rand.Rand) Command {
	command := Command{Timeout: 5 * time.Second}
	if r.Intn(2) == 0 {
		// Likely permitted: a plain program, arguments that are odd but not forbidden.
		command.Program = []string{"ls", "rg", "find", "pytest", "cargo", "go", "uv", "pwd"}[r.Intn(8)]
		command.Cwd = []string{"", Root, "/workspace", "/workspace/a b"}[r.Intn(4)]
		for range r.Intn(8) {
			argument := randomArgument(r)
			if strings.HasPrefix(argument, "/") || strings.ContainsRune(argument, 0) || len(argument) > 3000 && r.Intn(2) == 0 {
				argument = "'" + randomText(r, 12)
			}
			command.Args = append(command.Args, argument)
		}
		return command
	}
	command.Program = programs[r.Intn(len(programs))]
	command.Cwd = directories[r.Intn(len(directories))]
	count := r.Intn(8)
	if r.Intn(20) == 0 {
		count = 60 + r.Intn(10) // around the count limit
	}
	for range count {
		command.Args = append(command.Args, randomArgument(r))
	}
	switch r.Intn(12) {
	case 0:
		command.Timeout = 0
	case 1:
		command.Timeout = 16 * time.Minute
	case 2:
		command.Timeout = -time.Second
	}
	return command
}

var pathPieces = []string{"src", "a b", "it's", "é", "日本語", "🙂", "$(x)", ";", "-rf", "*.go", "index.ts", ".hidden", "new\nline", `q"uote`, `back\slash`, ":", "..", ".", "", "\x00"}

// randomPath is any path at all; about two thirds are inside the workspace.
func randomPath(r *rand.Rand) string {
	prefix := []string{"/workspace", "/workspace", "/workspace/repo", "/workspace/repo", "", "/", "/tmp", "/workspace-escape", "/etc", "workspace", "/workspace/.."}[r.Intn(11)]
	var b strings.Builder
	b.WriteString(prefix)
	for range 1 + r.Intn(4) {
		b.WriteString("/")
		if r.Intn(6) == 0 {
			b.WriteString(pathPieces[r.Intn(len(pathPieces))])
		} else {
			b.WriteString(pathPieces[r.Intn(13)]) // the harmless-to-the-policy ones
		}
	}
	return b.String()
}

// randomContent is arbitrary bytes, now and then above the size limit.
func randomContent(r *rand.Rand) []byte {
	size := r.Intn(2048)
	switch r.Intn(40) {
	case 0:
		size = MaxFileBytes
	case 1:
		size = MaxFileBytes + 1 + r.Intn(100)
	case 2:
		size = 0
	}
	content := make([]byte, size)
	r.Read(content)
	return content
}

// shellWords reads a command line back the way a POSIX shell splits it: single quotes, double
// quotes, backslashes and blanks. An unquoted character the shell would act on fails the parse:
// such a line would not have run as argv.
func shellWords(t *testing.T, line string) []string {
	t.Helper()
	var words []string
	var word strings.Builder
	inWord := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				t.Fatalf("unterminated single quote in %q", line)
			}
			word.WriteString(line[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case c == '"':
			end := strings.IndexByte(line[i+1:], '"')
			if end < 0 {
				t.Fatalf("unterminated double quote in %q", line)
			}
			inner := line[i+1 : i+1+end]
			if strings.ContainsAny(inner, "$`\\!") {
				t.Fatalf("double quotes hold shell syntax in %q", line)
			}
			word.WriteString(inner)
			i += end + 1
			inWord = true
		case c == ' ':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case strings.IndexByte("\t\n|&;<>()$`\\*?[]{}~#!=%", c) >= 0:
			t.Fatalf("unquoted %q in command line %q", c, line)
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words
}

// realShellWords asks a real shell how it reads the arguments of a command line, when there is
// one. The line goes in on stdin, since one argument of a process cannot hold a long line.
func realShellWords(t *testing.T, line string) (words []string, available bool) {
	t.Helper()
	shell, err := exec.LookPath("sh")
	if err != nil {
		return nil, false
	}
	program, rest, _ := strings.Cut(line, " ")
	_ = program
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, shell, "-s")
	command.Stdin = strings.NewReader("printf '%s\\0' x " + rest + "\n")
	out, err := command.Output()
	if err != nil {
		t.Fatalf("the shell refused %q: %v", line, err)
	}
	words = strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	return words[1:], true
}
