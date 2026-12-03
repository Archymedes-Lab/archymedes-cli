package outcomes

import (
	"regexp"
	"strings"
	"testing"

	"github.com/chrisnkuno/friday-cli/internal/account/jsjson"
)

func capture(run func(IO), deps Deps) string {
	var out strings.Builder
	run(IO{Deps: deps, Write: func(text string) { out.WriteString(text) }})
	return out.String()
}

func compactErr(text string) error { _, err := jsjson.Parse(text); return err }

func compact(t *testing.T, text string) string {
	t.Helper()
	value, err := jsjson.Parse(text)
	if err != nil {
		t.Fatalf("not JSON: %v\n%s", err, text)
	}
	return jsjson.Stringify(value, "")
}

type cli struct {
	f   *fixture
	out strings.Builder
}

func (c *cli) run(deps Deps, confirm func(string) bool, words ...string) int {
	c.out.Reset()
	return RunCommand(ctx, Parse(words), IO{Deps: deps, Write: func(text string) { c.out.WriteString(text) }, Confirm: confirm})
}

func yes(string) bool { return true }
func no(string) bool  { return false }

func TestParsesOnOffStatusAndPreviewAndDefaultsToStatus(t *testing.T) {
	if got := Parse(nil); got != (Command{Kind: "status"}) {
		t.Error(got)
	}
	for _, kind := range []string{"on", "off", "status", "preview"} {
		if got := Parse([]string{kind}); got != (Command{Kind: kind}) {
			t.Error(got)
		}
	}
	if got := Parse([]string{"maybe"}); got != (Command{"invalid", `Unknown outcomes command "maybe". Use on, off, status or preview.`}) {
		t.Error(got)
	}
	if got := Parse([]string{"on", "now"}); got != (Command{"invalid", "friday outcomes takes one word: on, off, status or preview"}) {
		t.Error(got)
	}
}

func TestAnInvalidCommandSaysWhyAndExitsWithUsage(t *testing.T) {
	c := &cli{f: newFixture(t)}
	if code := c.run(c.f.deps(), nil, "maybe"); code != 2 || c.out.String() != "Unknown outcomes command \"maybe\". Use on, off, status or preview.\n" {
		t.Errorf("%d %q", code, c.out.String())
	}
	if len(files(t, c.f.dir)) != 0 {
		t.Error("wrote something")
	}
}

func TestStatusWhenOff(t *testing.T) {
	c := &cli{f: newFixture(t)}
	if code := c.run(c.f.with(map[string]string{}), nil); code != 0 {
		t.Fatal(code)
	}
	want := "Outcome reporting: off (the default)\nInstall id: none in use\nDestination: none (ARCHYMEDES_OUTCOMES_URL not set)\nQueued: 0\n"
	if c.out.String() != want {
		t.Errorf("%q", c.out.String())
	}
	if len(files(t, c.f.dir)) != 0 {
		t.Error("status wrote something")
	}
}

func TestStatusWhenOnShowsTheInstallDestinationQueueAndWhatBlocksIt(t *testing.T) {
	c := &cli{f: newFixture(t)}
	state := must[State](t)(SetReporting(ctx, true, c.f.deps()))
	must[Recorded](t)(Record(task, c.f.deps()))
	c.f.service.setStatus(503)
	env := map[string]string{"ARCHYMEDES_OUTCOMES_URL": c.f.service.server.URL, "CI": "1"}
	c.run(c.f.with(env), nil, "status")
	want := "Outcome reporting: on (since 2026-11-01T12:00:00.000Z)\nInstall id: " + state.InstallID + "\nDestination: " + c.f.service.server.URL + "/v1/outcomes\nQueued: 1\nBlocked: running in CI\n"
	if c.out.String() != want {
		t.Errorf("%q", c.out.String())
	}
	c.run(c.f.deps(), nil, "off")
	c.run(c.f.deps(), nil)
	if !strings.HasSuffix(c.out.String(), "Queued: 0\nErasure requests waiting to be delivered: 1\n") {
		t.Errorf("%q", c.out.String())
	}
}

func TestOnRefusesWithoutAPersonToAskAndChangesNothing(t *testing.T) {
	c := &cli{f: newFixture(t)}
	if code := c.run(c.f.with(map[string]string{}), nil, "on"); code != 5 {
		t.Fatal(code)
	}
	want := "Outcome reporting records one anonymous event per finished task: engine, provider, model family,\n" +
		"effort, counts, buckets and exit status. Never prompts, code, paths, repository or file names, or\n" +
		"error text. Custom or fine-tuned model names are reported only as \"custom\".\n" +
		"ARCHYMEDES_OUTCOMES_URL is not set, so nothing would be sent; events would wait in a local queue.\n" +
		"See exactly what would be sent: friday outcomes preview. Turn off (and erase): friday outcomes off.\n" +
		"\nOutcome reporting needs your own yes, so it cannot be turned on from a script, CI job or agent.\n" +
		"Run `friday outcomes on` yourself in an interactive terminal. Nothing was changed.\n"
	if c.out.String() != want {
		t.Errorf("%q", c.out.String())
	}
	if ReadState(c.f.deps()).Enabled || len(files(t, c.f.dir)) != 0 {
		t.Error("changed something")
	}
	if got := must[Recorded](t)(Record(task, c.f.deps())); got != RecordedOff {
		t.Error(got)
	}
}

func TestOnTurnsOnOnlyForAnExplicitYes(t *testing.T) {
	c := &cli{f: newFixture(t)}
	asked := ""
	if code := c.run(c.f.deps(), func(q string) bool { asked = q; return false }, "on"); code != 0 {
		t.Fatal(code)
	}
	if asked != "Turn outcome reporting on? [y/N] " || !strings.HasSuffix(c.out.String(), "\n\nNothing changed: outcome reporting stays off.\n") {
		t.Errorf("%q %q", asked, c.out.String())
	}
	if !strings.Contains(c.out.String(), "Events are sent in batches to "+c.f.service.server.URL+"/v1/outcomes.\n") || !strings.Contains(c.out.String(), "Never prompts, code, paths") {
		t.Errorf("%q", c.out.String())
	}
	if ReadState(c.f.deps()).Enabled {
		t.Fatal("a no turned it on")
	}
	if code := c.run(c.f.deps(), yes, "on"); code != 0 || !strings.HasSuffix(c.out.String(), "Outcome reporting is on (since 2026-11-01T12:00:00.000Z).\n") {
		t.Errorf("%d %q", code, c.out.String())
	}
	if !ReadState(c.f.deps()).Enabled {
		t.Error("a yes did not turn it on")
	}
}

func TestOnSaysWhatBlocksIt(t *testing.T) {
	c := &cli{f: newFixture(t)}
	c.run(c.f.with(map[string]string{"DO_NOT_TRACK": "1"}), no, "on")
	if !strings.Contains(c.out.String(), "Nothing is recorded or sent while DO_NOT_TRACK is set.\n") {
		t.Errorf("%q", c.out.String())
	}
}

func TestDoesNotAskAgainOnceConsentExistsAndOffAlwaysWorks(t *testing.T) {
	c := &cli{f: newFixture(t)}
	c.run(c.f.deps(), yes, "on")
	if code := c.run(c.f.deps(), nil, "on"); code != 0 || c.out.String() != "Outcome reporting is already on (since 2026-11-01T12:00:00.000Z). Turn off (and erase): friday outcomes off.\n" {
		t.Errorf("%d %q", code, c.out.String())
	}
	if code := c.run(c.f.deps(), nil, "off"); code != 0 || c.out.String() != "Outcome reporting is off. The local queue is cleared and this install has a new id.\nErasure of everything sent under the previous id was requested and accepted.\n" {
		t.Errorf("%d %q", code, c.out.String())
	}
	if ReadState(c.f.deps()).Enabled {
		t.Error("still on")
	}
	c.f.service.setStatus(500)
	c.run(c.f.deps(), yes, "on")
	c.run(c.f.deps(), nil, "off")
	if !strings.Contains(c.out.String(), "Erasure requested; 1 request(s) could not be delivered yet and will be retried on a later run.\n") {
		t.Errorf("%q", c.out.String())
	}
}

func TestPreviewPrintsASampleWhenNothingIsQueued(t *testing.T) {
	c := &cli{f: newFixture(t)}
	if code := c.run(c.f.with(map[string]string{}), nil, "preview"); code != 0 {
		t.Fatal(code)
	}
	head, body, _ := strings.Cut(c.out.String(), "\n")
	if head != "Nothing is queued; a sample of one event, exactly as it would be sent to ARCHYMEDES_OUTCOMES_URL (not set: nothing would be sent):" {
		t.Errorf("%q", head)
	}
	id := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`)
	want := `{"events":[{"schema":"archymedes.outcome/v1","id":"ID","product":"friday","kind":"task","occurredAt":"2026-11-01T12:00:00.000Z","installId":"ID","appVersion":"3.12.6","consent":{"scope":"outcomes","grantedAt":"2026-11-01T12:00:00.000Z"},"features":{"engine":"archymedes","route":"direct","provider":"anthropic","model":"claude-sonnet-4.5","effort":"medium","tool_calls":6,"repairs":0,"turns":4,"duration_bucket":"lt_1m","cost_bucket_rwf":"lt_1k","exit_status":"completed"},"outcome":{"label":"completed","value":1}}]}`
	if got := id.ReplaceAllString(compact(t, body), "ID"); got != want {
		t.Errorf("%s", got)
	}
	if !strings.HasPrefix(body, "{\n  \"events\": [\n    {\n      \"schema\": \"archymedes.outcome/v1\",\n") {
		t.Errorf("not indented by two: %q", body[:60])
	}
	if len(files(t, c.f.dir)) != 0 || len(c.f.service.seen()) != 0 {
		t.Error("preview wrote or sent")
	}
}

func TestPreviewNamesTheNextBatchAndWhereItGoes(t *testing.T) {
	c := &cli{f: newFixture(t)}
	c.run(c.f.deps(), yes, "on")
	must[Recorded](t)(Record(task, c.f.deps()))
	c.run(c.f.deps(), nil, "preview")
	head, _, _ := strings.Cut(c.out.String(), "\n")
	if head != "The next batch (up to 100 events), exactly as it would be sent to "+c.f.service.server.URL+"/v1/outcomes:" {
		t.Errorf("%q", head)
	}
	if len(c.f.service.seen()) != 0 {
		t.Error("preview sent")
	}
}
