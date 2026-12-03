package sandbox

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
)

// The policy is the security boundary every provider applies before it does anything: which
// programs may run at all, with which arguments, and which files may be read or written. It is the
// port of packages/core/src/sandbox-policy.ts, and it only ever narrows.

// allowedPrograms is every program the system is willing to run in a sandbox.
var allowedPrograms = []string{"bun", "npm", "git", "node", "python", "python3", "pytest", "uv", "cargo", "go", "rg", "ls", "pwd", "find"}

// baseTemplatePrograms is what E2B's stock `base` template ships, probed in a live sandbox: what
// is permitted and what is installed are different questions.
var baseTemplatePrograms = []string{"npm", "git", "node", "python", "python3", "ls", "pwd", "find"}

// blockedArguments run a program, a configuration or a deletion wherever they appear.
var blockedArguments = []string{"-c", "--config-env", "--exec", "--exec-path", "--pre", "--pre-glob", "--upload-pack", "-delete", "-exec", "-execdir", "-ok", "-okdir"}

var (
	allowedGitSubcommands   = []string{"diff", "log", "rev-parse", "show", "status"}
	scriptRunnerSubcommands = []string{"test", "run"}
	inlineEvalFlags         = []string{"-e", "--eval", "-p", "--print", "-c"}
	inlineEvalPrograms      = []string{"node", "python", "python3"}
)

const (
	// MaxArguments is how many arguments one command may carry.
	MaxArguments = 64
	// MaxArgumentLength is the longest one argument may be, in UTF-16 code units as the
	// TypeScript policy counts them.
	MaxArgumentLength = 4096
	// MaxCommandTimeout is the longest one command may run.
	MaxCommandTimeout = 15 * time.Minute
	// MaxFileBytes is the largest file a provider writes.
	MaxFileBytes = 1_000_000
	// workspace is the folder nothing may leave.
	workspace = "/workspace"
)

// AllowedPrograms is every program the policy permits, in the order the model is told them.
func AllowedPrograms() []string { return slices.Clone(allowedPrograms) }

// BaseTemplatePrograms is what E2B's stock `base` template ships.
func BaseTemplatePrograms() []string { return slices.Clone(baseTemplatePrograms) }

// AllowedGitSubcommands is the read-only git subcommands a sandbox may run.
func AllowedGitSubcommands() []string { return slices.Clone(allowedGitSubcommands) }

// ScriptRunnerSubcommands is what npm and bun may run: a declared script or the tests.
func ScriptRunnerSubcommands() []string { return slices.Clone(scriptRunnerSubcommands) }

// InlineEvalFlags is the flags that make node and python run their argument as a program.
func InlineEvalFlags() []string { return slices.Clone(inlineEvalFlags) }

// InlineEvalPrograms is the programs InlineEvalFlags is refused for.
func InlineEvalPrograms() []string { return slices.Clone(inlineEvalPrograms) }

// AvailablePrograms is what a model may be offered: permitted by the policy and present in the
// image. A nil list means the stock `base` template.
func AvailablePrograms(templatePrograms []string) []string {
	if templatePrograms == nil {
		templatePrograms = baseTemplatePrograms
	}
	var out []string
	for _, program := range allowedPrograms {
		if slices.Contains(templatePrograms, program) {
			out = append(out, program)
		}
	}
	return out
}

// utf16Length is a string's length as JavaScript counts it.
func utf16Length(s string) int { return len(utf16.Encode([]rune(s))) }

func insideWorkspace(path string) bool {
	return path == workspace || strings.HasPrefix(path, workspace+"/")
}

func checkWorkspacePath(path, label string) error {
	if !insideWorkspace(path) || slices.Contains(strings.Split(path, "/"), "..") {
		return fmt.Errorf("%s must stay inside /workspace", label)
	}
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("%s must not contain a NUL byte", label)
	}
	return nil
}

// ValidateCommand refuses a command the policy does not permit. Every provider calls it before
// the command goes anywhere.
func ValidateCommand(command Command) error {
	if !slices.Contains(allowedPrograms, command.Program) {
		return fmt.Errorf("program is not allowed in coding sandboxes: %s", command.Program)
	}
	if command.Timeout < time.Millisecond || command.Timeout > MaxCommandTimeout {
		return errors.New("command timeout must be between 1ms and 15 minutes")
	}
	if len(command.Args) > MaxArguments {
		return errors.New("command arguments exceed the sandbox policy")
	}
	for _, argument := range command.Args {
		if utf16Length(argument) > MaxArgumentLength {
			return errors.New("command arguments exceed the sandbox policy")
		}
	}
	if command.Cwd != "" {
		if err := checkWorkspacePath(command.Cwd, "cwd"); err != nil {
			return err
		}
	}
	for _, argument := range command.Args {
		if slices.Contains(blockedArguments, argument) {
			return errors.New("command contains an argument blocked by the sandbox policy")
		}
	}
	for _, argument := range command.Args {
		if strings.HasPrefix(argument, "/") && !insideWorkspace(argument) {
			return errors.New("absolute command arguments must stay inside /workspace")
		}
	}
	// No operating system can pass a NUL inside an argument, so one that holds it would reach
	// the program as something other than what was checked here.
	for _, argument := range command.Args {
		if strings.ContainsRune(argument, 0) {
			return errors.New("command arguments must not contain a NUL byte")
		}
	}
	if slices.Contains(inlineEvalPrograms, command.Program) {
		for _, argument := range command.Args {
			if slices.Contains(inlineEvalFlags, argument) {
				return errors.New("inline program evaluation is blocked")
			}
		}
	}
	if command.Program == "git" {
		subcommand := ""
		for _, argument := range command.Args {
			if !strings.HasPrefix(argument, "-") {
				subcommand = argument
				break
			}
		}
		if !slices.Contains(allowedGitSubcommands, subcommand) {
			return errors.New("git command is not read-only")
		}
	}
	if command.Program == "bun" || command.Program == "npm" {
		if len(command.Args) > 0 && command.Args[0] != "" && !slices.Contains(scriptRunnerSubcommands, command.Args[0]) {
			return fmt.Errorf("%s command must run a declared script or test", command.Program)
		}
	}
	return nil
}

// ValidateFile refuses a file outside /workspace or above MaxFileBytes. A read passes nil content.
func ValidateFile(path string, content []byte) error {
	if err := checkWorkspacePath(path, "file path"); err != nil {
		return err
	}
	if len(content) > MaxFileBytes {
		return errors.New("sandbox file exceeds the 1MB limit")
	}
	return nil
}

// checkRuntime is the lifetime rule both providers share: whole seconds, one second to one hour.
func checkRuntime(request Request) (seconds int, err error) {
	if request.MaxRuntime < time.Second || request.MaxRuntime > time.Hour || request.MaxRuntime%time.Second != 0 {
		return 0, errors.New("maxRuntimeSeconds must be between 1 and 3600")
	}
	return int(request.MaxRuntime / time.Second), nil
}

// template is the request's template, "coding" when it names none.
func (r Request) template() string {
	if r.Template == "" {
		return "coding"
	}
	return r.Template
}
