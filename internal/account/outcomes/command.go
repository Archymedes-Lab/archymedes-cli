package outcomes

import (
	"context"
	"fmt"
	"strings"
)

// Exit codes the command returns (packages/friday-cli/src/cli/exit-codes.ts).
const (
	exitUsage         = 2
	exitNeedsApproval = 5
)

// Command is a parsed `friday outcomes …`: Kind is on, off, status, preview or invalid.
type Command struct {
	Kind   string
	Reason string
}

// Parse reads the words after `outcomes`. No word is status.
func Parse(words []string) Command {
	if len(words) > 1 {
		return Command{Kind: "invalid", Reason: "friday outcomes takes one word: on, off, status or preview"}
	}
	if len(words) == 0 {
		return Command{Kind: "status"}
	}
	switch words[0] {
	case "on", "off", "status", "preview":
		return Command{Kind: words[0]}
	}
	return Command{Kind: "invalid", Reason: fmt.Sprintf("Unknown outcomes command \"%s\". Use on, off, status or preview.", words[0])}
}

// IO is where the command writes and whom it asks.
type IO struct {
	Deps
	Write func(text string)
	// Confirm asks the person a yes/no question and is true only on an explicit yes. Set only when
	// a person is at an interactive terminal; without it `on` refuses, so a script, a CI job or an
	// agent running shell commands cannot grant consent on anyone's behalf.
	Confirm func(question string) bool
}

// RunCommand is `friday outcomes on|off|status|preview`: the only switch for outcome reporting.
func RunCommand(ctx context.Context, command Command, io IO) int {
	write := io.Write
	if command.Kind == "invalid" {
		write(command.Reason + "\n")
		return exitUsage
	}
	blocked := Blocked(io.env)
	endpoint := Endpoint(io.env)
	switch command.Kind {
	case "on":
		current := ReadState(io.Deps)
		if current.Enabled {
			write(fmt.Sprintf("Outcome reporting is already on (since %s). Turn off (and erase): friday outcomes off.\n", current.GrantedAt))
			return 0
		}
		lines := []string{
			"Outcome reporting records one anonymous event per finished task: engine, provider, model family,",
			"effort, counts, buckets and exit status. Never prompts, code, paths, repository or file names, or",
			"error text. Custom or fine-tuned model names are reported only as \"custom\".",
		}
		if endpoint != "" {
			lines = append(lines, fmt.Sprintf("Events are sent in batches to %s/v1/outcomes.", endpoint))
		} else {
			lines = append(lines, "ARCHYMEDES_OUTCOMES_URL is not set, so nothing would be sent; events would wait in a local queue.")
		}
		if blocked != "" {
			lines = append(lines, fmt.Sprintf("Nothing is recorded or sent while %s.", blocked))
		}
		lines = append(lines, "See exactly what would be sent: friday outcomes preview. Turn off (and erase): friday outcomes off.", "")
		disclosure := strings.Join(lines, "\n")
		if io.Confirm == nil {
			write(disclosure + "\nOutcome reporting needs your own yes, so it cannot be turned on from a script, CI job or agent.\nRun `friday outcomes on` yourself in an interactive terminal. Nothing was changed.\n")
			return exitNeedsApproval
		}
		write(disclosure + "\n")
		if !io.Confirm("Turn outcome reporting on? [y/N] ") {
			write("Nothing changed: outcome reporting stays off.\n")
			return 0
		}
		state, err := SetReporting(ctx, true, io.Deps)
		if err != nil {
			write(fmt.Sprintf("Could not save the choice: %v\n", err))
			return 1
		}
		write(fmt.Sprintf("Outcome reporting is on (since %s).\n", state.GrantedAt))
		return 0
	case "off":
		state, err := SetReporting(ctx, false, io.Deps)
		if err != nil {
			write(fmt.Sprintf("Could not save the choice: %v\n", err))
			return 1
		}
		erasure := "Erasure of everything sent under the previous id was requested and accepted."
		if n := len(state.PendingErasure); n > 0 {
			erasure = fmt.Sprintf("Erasure requested; %d request(s) could not be delivered yet and will be retried on a later run.", n)
		}
		write(strings.Join([]string{
			"Outcome reporting is off. The local queue is cleared and this install has a new id.",
			erasure,
			"",
		}, "\n"))
		return 0
	case "preview":
		preview := PreviewNext(io.Deps)
		what := fmt.Sprintf("The next batch (up to %d events)", BatchLimit)
		if preview.Sample {
			what = "Nothing is queued; a sample of one event"
		}
		where := preview.URL
		if where == "" {
			where = "ARCHYMEDES_OUTCOMES_URL (not set: nothing would be sent)"
		}
		write(fmt.Sprintf("%s, exactly as it would be sent to %s:\n", what, where))
		write(preview.Body.Pretty() + "\n")
		return 0
	}
	state := ReadState(io.Deps)
	queued := len(ReadQueue(io.Deps))
	reporting, install, destination := "off (the default)", "none in use", "none (ARCHYMEDES_OUTCOMES_URL not set)"
	if state.Enabled {
		reporting = fmt.Sprintf("on (since %s)", state.GrantedAt)
		install = state.InstallID
	}
	if endpoint != "" {
		destination = endpoint + "/v1/outcomes"
	}
	lines := []string{
		"Outcome reporting: " + reporting,
		"Install id: " + install,
		"Destination: " + destination,
		fmt.Sprintf("Queued: %d", queued),
	}
	if blocked != "" {
		lines = append(lines, "Blocked: "+blocked)
	}
	if n := len(state.PendingErasure); n > 0 {
		lines = append(lines, fmt.Sprintf("Erasure requests waiting to be delivered: %d", n))
	}
	write(strings.Join(append(lines, ""), "\n"))
	return 0
}
