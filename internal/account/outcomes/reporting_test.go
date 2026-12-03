package outcomes

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type call struct{ Method, Path, Body string }

// service is the outcomes service as the TypeScript tests describe it: it records every request
// and answers with one status.
type service struct {
	t      *testing.T
	mu     sync.Mutex
	calls  []call
	status int
	gate   chan struct{}
	server *httptest.Server
}

func newService(t *testing.T) *service {
	s := &service{t: t, status: 202}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.calls = append(s.calls, call{r.Method, r.URL.Path, string(body)})
		status, gate := s.status, s.gate
		s.mu.Unlock()
		if gate != nil {
			<-gate
		}
		if ct := r.Header.Get("Content-Type"); r.Method == http.MethodPost && ct != "application/json" {
			t.Errorf("content type %q", ct)
		}
		for name := range r.Header {
			switch name {
			case "Content-Type", "Content-Length", "User-Agent", "Accept-Encoding":
			default:
				t.Errorf("unexpected header %s", name) // no cookie, no authorization, nothing that names a person
			}
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *service) setStatus(status int) { s.mu.Lock(); s.status = status; s.mu.Unlock() }
func (s *service) seen() []call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]call(nil), s.calls...)
}

type fixture struct {
	dir     string
	clock   time.Time
	service *service
	env     map[string]string
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{dir: t.TempDir(), clock: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), service: newService(t)}
	f.env = map[string]string{"ARCHYMEDES_OUTCOMES_URL": f.service.server.URL}
	return f
}

func (f *fixture) deps() Deps { return f.with(f.env) }
func (f *fixture) with(env map[string]string) Deps {
	return Deps{Getenv: func(k string) string { return env[k] }, Dir: f.dir, Now: func() time.Time { return f.clock }, AppVersion: "3.12.6", HTTP: f.service.server.Client()}
}

var task = TaskInput{Engine: "archymedes", Provider: "openai", Model: "gpt-4o", Status: "completed", ToolCalls: 3, Iterations: 2, ElapsedMs: ptr(9_000)}

var ctx = context.Background()

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func files(t *testing.T, dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestOffByDefaultNothingQueuedNothingSent(t *testing.T) {
	f := newFixture(t)
	if ReadState(f.deps()).Enabled {
		t.Error("enabled")
	}
	if got := must[Recorded](t)(Record(task, f.deps())); got != RecordedOff {
		t.Error(got)
	}
	if got := must[Flushed](t)(Flush(ctx, f.deps())); got.Status != "off" {
		t.Error(got)
	}
	if len(ReadQueue(f.deps())) != 0 || len(f.service.seen()) != 0 || len(files(t, f.dir)) != 0 {
		t.Error("something was queued, sent or written")
	}
}

func TestQueuesAndSendsOnlyAfterAnExplicitOn(t *testing.T) {
	f := newFixture(t)
	state := must[State](t)(SetReporting(ctx, true, f.deps()))
	if !state.Enabled || state.GrantedAt != "2026-11-01T12:00:00.000Z" {
		t.Fatalf("%+v", state)
	}
	if got := must[Recorded](t)(Record(task, f.deps())); got != RecordedQueued {
		t.Fatal(got)
	}
	queue := ReadQueue(f.deps())
	if len(queue) != 1 || queue[0].InstallID() != state.InstallID || !strings.Contains(queue[0].JSON(), `"consent":{"scope":"outcomes","grantedAt":"2026-11-01T12:00:00.000Z"}`) {
		t.Fatalf("%v", queue)
	}
	if got := must[Flushed](t)(Flush(ctx, f.deps())); got != (Flushed{"sent", 1}) {
		t.Fatal(got)
	}
	want := call{"POST", "/v1/outcomes", `{"events":[` + queue[0].JSON() + `]}`}
	if calls := f.service.seen(); len(calls) != 1 || calls[0] != want {
		t.Errorf("%v", calls)
	}
	if len(ReadQueue(f.deps())) != 0 {
		t.Error("queue not emptied")
	}
}

func TestOptOutsStopRecordingAndEveryNetworkCallEvenWhenEnabled(t *testing.T) {
	for name, extra := range map[string][2]string{"DO_NOT_TRACK": {"DO_NOT_TRACK", "1"}, "CI": {"CI", "true"}, "telemetry off": {"ARCHYMEDES_TELEMETRY", "off"}, "test run": {"NODE_ENV", "test"}} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			must[State](t)(SetReporting(ctx, true, f.deps()))
			blocked := f.with(map[string]string{"ARCHYMEDES_OUTCOMES_URL": f.service.server.URL, extra[0]: extra[1]})
			if Blocked(blocked.Getenv) == "" {
				t.Fatal("not blocked")
			}
			if got := must[Recorded](t)(Record(task, blocked)); got != RecordedBlocked {
				t.Error(got)
			}
			if got := must[Flushed](t)(Flush(ctx, blocked)); got.Status != "blocked" {
				t.Error(got)
			}
			must[State](t)(SetReporting(ctx, false, blocked))
			if len(ReadQueue(blocked)) != 0 || len(f.service.seen()) != 0 {
				t.Error("recorded or sent while blocked")
			}
		})
	}
	for _, off := range []string{"0", "false", "FALSE", " "} {
		if got := Blocked(func(k string) string { return map[string]string{"DO_NOT_TRACK": off}[k] }); got != "" {
			t.Errorf("DO_NOT_TRACK=%q blocks: %s", off, got)
		}
	}
}

func TestNoNetworkCallWithoutAURL(t *testing.T) {
	f := newFixture(t)
	none := f.with(map[string]string{})
	must[State](t)(SetReporting(ctx, true, none))
	if got := must[Recorded](t)(Record(task, none)); got != RecordedQueued {
		t.Error(got)
	}
	if got := must[Flushed](t)(Flush(ctx, none)); got.Status != "no-url" {
		t.Error(got)
	}
	if len(f.service.seen()) != 0 {
		t.Error("called")
	}
}

func TestEndpointIsHTTPSOnlyExceptForThisComputer(t *testing.T) {
	cases := map[string]string{
		"https://outcomes.example":       "https://outcomes.example",
		"https://Outcomes.Example:443//": "https://outcomes.example",
		"https://o.example/base/":        "https://o.example/base",
		"http://localhost:8787":          "http://localhost:8787",
		"http://127.0.0.1:9/":            "http://127.0.0.1:9",
		"http://[::1]:9":                 "http://[::1]:9",
		"http://outcomes.example":        "",
		"http://localhost.evil.com":      "",
		"ftp://outcomes.example":         "",
		"outcomes.example":               "",
		"not a url":                      "",
		"":                               "",
	}
	for raw, want := range cases {
		if got := Endpoint(func(string) string { return raw }); got != want {
			t.Errorf("Endpoint(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestFlushesInBatchesOfAtMost100AndBoundsTheQueue(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	for i := 0; i < 150; i++ {
		must[Recorded](t)(Record(task, f.deps()))
	}
	if got := must[Flushed](t)(Flush(ctx, f.deps())); got != (Flushed{"sent", 150}) {
		t.Fatal(got)
	}
	calls := f.service.seen()
	if len(calls) != 2 {
		t.Fatalf("%d calls", len(calls))
	}
	for i, want := range []int{100, 50} {
		errs, valid, invalid := ValidateBatch(calls[i].Body)
		if len(errs) > 0 || len(invalid) > 0 || valid != want {
			t.Errorf("batch %d: %v %d %v", i, errs, valid, invalid)
		}
	}

	// The bound is the queue's: seed a full queue, then record past it.
	must[Recorded](t)(Record(task, f.deps()))
	file := filepath.Join(f.dir, QueueFile)
	data, _ := os.ReadFile(file)
	template := strings.TrimSpace(string(data))
	var seeded strings.Builder
	for i := 0; i < QueueLimit; i++ {
		seeded.WriteString(regexp.MustCompile(`"id":"[^"]+"`).ReplaceAllString(template, `"id":"`+NewUUID()+`"`) + "\n")
	}
	if err := os.WriteFile(file, []byte(seeded.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		must[Recorded](t)(Record(task, f.with(map[string]string{})))
	}
	if got := len(ReadQueue(f.deps())); got != QueueLimit {
		t.Errorf("queue holds %d", got)
	}
}

func TestBacksOffAfterAFailureKeepsTheQueueAndResetsOnceASendLands(t *testing.T) {
	f := newFixture(t)
	start := f.clock
	must[State](t)(SetReporting(ctx, true, f.deps()))
	must[Recorded](t)(Record(task, f.deps()))
	f.service.setStatus(503)
	if got := must[Flushed](t)(Flush(ctx, f.deps())); got.Status != "failed" {
		t.Fatal(got)
	}
	first := ReadState(f.deps()).Backoff
	if len(ReadQueue(f.deps())) != 1 || first == nil || first.Failures != 1 || first.NextAttemptAt != float64(start.UnixMilli()+30_000) {
		t.Fatalf("%+v", first)
	}
	if got := must[Flushed](t)(Flush(ctx, f.deps())); got.Status != "backoff" || len(f.service.seen()) != 1 {
		t.Fatal(got)
	}

	f.clock = time.UnixMilli(int64(first.NextAttemptAt))
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	unreachable := f.deps()
	unreachable.Getenv = func(k string) string {
		if k == "ARCHYMEDES_OUTCOMES_URL" {
			return closed.URL
		}
		return f.env[k]
	}
	if got := must[Flushed](t)(Flush(ctx, unreachable)); got.Status != "failed" {
		t.Fatal(got)
	}
	second := ReadState(f.deps()).Backoff
	if second.Failures != 2 || second.NextAttemptAt-float64(f.clock.UnixMilli()) != 60_000 {
		t.Fatalf("%+v", second)
	}

	f.clock = time.UnixMilli(int64(second.NextAttemptAt))
	f.service.setStatus(202)
	if got := must[Flushed](t)(Flush(ctx, f.deps())); got != (Flushed{"sent", 1}) {
		t.Fatal(got)
	}
	if ReadState(f.deps()).Backoff != nil {
		t.Error("backoff kept")
	}
}

func TestBackoffIsCappedAtSixHours(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	must[Recorded](t)(Record(task, f.deps()))
	f.service.setStatus(500)
	for i := 0; i < 40; i++ {
		must[Flushed](t)(Flush(ctx, f.deps()))
		b := ReadState(f.deps()).Backoff
		if wait := b.NextAttemptAt - float64(f.clock.UnixMilli()); wait > backoffCapMs || wait < backoffBaseMs {
			t.Fatalf("failure %v waits %v ms", b.Failures, wait)
		}
		f.clock = time.UnixMilli(int64(b.NextAttemptAt))
	}
}

func TestDropsABatchTheServerRefusesAsInvalid(t *testing.T) {
	for _, status := range []int{400, 413, 422} {
		f := newFixture(t)
		must[State](t)(SetReporting(ctx, true, f.deps()))
		must[Recorded](t)(Record(task, f.deps()))
		f.service.setStatus(status)
		if got := must[Flushed](t)(Flush(ctx, f.deps())); got.Status != "sent" || len(ReadQueue(f.deps())) != 0 {
			t.Errorf("%d: %v", status, got)
		}
	}
}

func TestKeepsTheQueueWhenTheServiceRefusesForItsOwnReasons(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	must[Recorded](t)(Record(task, f.deps()))
	for _, refusal := range []int{401, 403, 404, 302, 429} {
		f.service.setStatus(refusal)
		if got := must[Flushed](t)(Flush(ctx, f.deps())); got.Status != "failed" || len(ReadQueue(f.deps())) != 1 {
			t.Fatalf("%d: %v", refusal, got)
		}
		f.clock = f.clock.Add(24 * time.Hour)
	}
	f.service.setStatus(202)
	if got := must[Flushed](t)(Flush(ctx, f.deps())); got != (Flushed{"sent", 1}) {
		t.Fatal(got)
	}
}

func TestNeverFollowsARedirectWithABatch(t *testing.T) {
	f := newFixture(t)
	elsewhere := newService(t)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.server.URL+"/v1/outcomes", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	deps := f.with(map[string]string{"ARCHYMEDES_OUTCOMES_URL": redirect.URL})
	must[State](t)(SetReporting(ctx, true, deps))
	must[Recorded](t)(Record(task, deps))
	if got := must[Flushed](t)(Flush(ctx, deps)); got.Status != "failed" || len(elsewhere.seen()) != 0 {
		t.Errorf("%v, %d requests followed", got, len(elsewhere.seen()))
	}
}

func TestScrubsAModelIDAnOlderVersionQueued(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	must[Recorded](t)(Record(task, f.deps()))
	file := filepath.Join(f.dir, QueueFile)
	data, _ := os.ReadFile(file)
	if err := os.WriteFile(file, []byte(strings.Replace(string(data), `"model":"gpt-4o"`, `"model":"ollama:acme-payroll-v2"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if model, _ := ReadQueue(f.deps())[0].Feature("model"); model != "custom" {
		t.Errorf("model %v", model)
	}
	if text := PreviewNext(f.deps()).Body.Pretty(); strings.Contains(text, "acme") {
		t.Error(text)
	}
	must[Flushed](t)(Flush(ctx, f.deps()))
	if body := f.service.seen()[0].Body; strings.Contains(body, "acme") || strings.Contains(body, "payroll") {
		t.Error(body)
	}
}

func TestATornOrInvalidQueueLineIsDroppedNotSent(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	must[Recorded](t)(Record(task, f.deps()))
	file := filepath.Join(f.dir, QueueFile)
	data, _ := os.ReadFile(file)
	good := strings.TrimSpace(string(data))
	withPrompt := strings.Replace(good, `"engine":"archymedes"`, `"engine":"archymedes","prompt":"fix the bug in /home/me"`, 1)
	if err := os.WriteFile(file, []byte(good[:40]+"\n"+withPrompt+"\n\n"+good+"\n{\"schema\":"), 0o600); err != nil {
		t.Fatal(err)
	}
	if queue := ReadQueue(f.deps()); len(queue) != 1 || queue[0].JSON() != good {
		t.Fatalf("%v", queue)
	}
}

func TestOffRequestsErasureClearsTheQueueAndRotatesTheInstallID(t *testing.T) {
	f := newFixture(t)
	on := must[State](t)(SetReporting(ctx, true, f.deps()))
	must[Recorded](t)(Record(task, f.deps()))
	off := must[State](t)(SetReporting(ctx, false, f.deps()))
	if off.Enabled || off.GrantedAt != "" || off.InstallID == on.InstallID || len(off.PendingErasure) != 0 {
		t.Errorf("%+v", off)
	}
	if len(ReadQueue(f.deps())) != 0 {
		t.Error("queue kept")
	}
	if calls := f.service.seen(); len(calls) != 1 || calls[0] != (call{"DELETE", "/v1/outcomes/install/" + on.InstallID, ""}) {
		t.Errorf("%v", calls)
	}
}

func TestKeepsAnUndeliveredErasureAndRetriesIt(t *testing.T) {
	f := newFixture(t)
	on := must[State](t)(SetReporting(ctx, true, f.deps()))
	f.service.setStatus(503)
	off := must[State](t)(SetReporting(ctx, false, f.deps()))
	if len(off.PendingErasure) != 1 || off.PendingErasure[0] != on.InstallID {
		t.Fatalf("%+v", off)
	}
	if got := ReadState(f.deps()).PendingErasure; len(got) != 1 {
		t.Fatalf("not saved: %v", got)
	}
	f.service.setStatus(204)
	Report(ctx, task, f.deps()) // reporting is off: nothing queued, but the erasure is retried
	if got := ReadState(f.deps()).PendingErasure; len(got) != 0 {
		t.Errorf("%v", got)
	}
	calls := f.service.seen()
	if len(calls) != 2 || calls[0] != calls[1] || calls[0].Method != "DELETE" || len(ReadQueue(f.deps())) != 0 {
		t.Errorf("%v", calls)
	}
}

func TestAnErasureTheServiceNeverHeardOfIsDone(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	f.service.setStatus(404)
	if off := must[State](t)(SetReporting(ctx, false, f.deps())); len(off.PendingErasure) != 0 {
		t.Errorf("%+v", off)
	}
}

func TestLosesNoEventRecordedWhileAFlushWaitsOnTheServer(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	for i := 0; i < 5; i++ {
		must[Recorded](t)(Record(task, f.deps()))
	}
	gate := make(chan struct{})
	f.service.mu.Lock()
	f.service.gate = gate
	f.service.mu.Unlock()
	done := make(chan Flushed)
	go func() { got, _ := Flush(ctx, f.deps()); done <- got }()
	time.Sleep(50 * time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = Record(task, f.deps()) }()
	}
	wg.Wait()
	everything := map[string]bool{}
	for _, e := range ReadQueue(f.deps()) {
		everything[e.ID()] = true
	}
	if len(everything) != 13 {
		t.Fatalf("%d events", len(everything))
	}
	close(gate)
	<-done
	sent := strings.Builder{}
	for _, c := range f.service.seen() {
		sent.WriteString(c.Body)
	}
	left := map[string]bool{}
	for _, e := range ReadQueue(f.deps()) {
		left[e.ID()] = true
	}
	for id := range everything {
		if !left[id] && !strings.Contains(sent.String(), id) {
			t.Errorf("lost %s", id)
		}
	}
}

func TestTheQueueChangesOnlyUnderItsLock(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	lock := filepath.Join(f.dir, QueueFile+".lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan Recorded)
	go func() { got, _ := Record(task, f.deps()); done <- got }()
	time.Sleep(150 * time.Millisecond)
	if len(ReadQueue(f.deps())) != 0 {
		t.Fatal("appended while the lock was held")
	}
	_ = os.Remove(lock)
	if got := <-done; got != RecordedQueued || len(ReadQueue(f.deps())) != 1 {
		t.Fatal(got)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Error("lock not released")
	}

	old := time.Now().Add(-time.Minute)
	_ = os.WriteFile(lock, nil, 0o600)
	_ = os.Chtimes(lock, old, old) // a process that died holding it
	if got := must[Recorded](t)(Record(task, f.deps())); got != RecordedQueued || len(ReadQueue(f.deps())) != 2 {
		t.Fatal(got)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Error("stale lock kept")
	}
}

func TestKeepsEveryBatchUnderTheServices64KiBLimit(t *testing.T) {
	f := newFixture(t)
	must[State](t)(SetReporting(ctx, true, f.deps()))
	heavy := task
	heavy.Effort, heavy.ActualModelRwf = "medium", ptr(500)
	heavy.RoutingReceipts = []Receipt{{Retries: 1, PredictedOutcomeScore: ptr(0.123456789), OutcomeScore: ptr(0.5)}}
	// Features the contract allows but this builder never writes make an event as large as one can be.
	wide := Build(heavy, Context{InstallID: ReadState(f.deps()).InstallID, GrantedAt: "2026-11-01T12:00:00.000Z", AppVersion: "3.12.6", Now: f.clock})
	var lines strings.Builder
	for i := 0; i < 100; i++ {
		event := Event{object: wide.object.Clone()}
		features := wide.Features().Clone()
		for k := 0; k < 50; k++ {
			features.Set(fmt.Sprintf("extra_feature_number_%d", k), strings.Repeat("v", 20))
		}
		event.object.Set("features", features).Set("id", NewUUID())
		lines.WriteString(event.JSON() + "\n")
	}
	if err := os.WriteFile(filepath.Join(f.dir, QueueFile), []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := must[Flushed](t)(Flush(ctx, f.deps())); got != (Flushed{"sent", 100}) {
		t.Fatal(got)
	}
	calls := f.service.seen()
	if len(calls) < 2 {
		t.Fatalf("%d requests: the events were meant to overflow one", len(calls))
	}
	for _, c := range calls {
		if len(c.Body) > MaxBatchBytes {
			t.Errorf("a body of %d bytes", len(c.Body))
		}
	}
}

// Invariant: for arbitrary outcomes, what preview shows is byte for byte what the reporter sends.
func TestPreviewEqualsTheBodyTheReporterSends(t *testing.T) {
	r := rand.New(rand.NewSource(42))
	pick := func(items ...string) string { return items[r.Intn(len(items))] }
	for round := 0; round < 25; round++ {
		f := newFixture(t)
		must[State](t)(SetReporting(ctx, true, f.deps()))
		n := 1 + r.Intn(130)
		for i := 0; i < n; i++ {
			input := TaskInput{
				Engine: pick("archymedes", "claude", "codex", "terminal", "my engine"), Provider: pick("", "openai", "anthropic", "acme corp"),
				Model:  pick("", "gpt-4o", "claude-sonnet-4.5", "ft:gpt-4o:contoso-legal", "/home/me/llama.gguf", "fix the bug"),
				Effort: pick("", "low", "high", "whatever"), Status: pick("completed", "failed", "cancelled", "Error: ENOENT /home/me/x"),
				ToolCalls: float64(r.Intn(40)), Iterations: float64(r.Intn(30)),
			}
			if r.Intn(2) == 0 {
				input.ElapsedMs, input.ActualModelRwf = ptr(r.Float64()*4e6), ptr(r.Float64()*2e4)
			}
			if r.Intn(3) == 0 {
				input.RoutingReceipts = []Receipt{{Retries: float64(r.Intn(4)), PredictedOutcomeScore: ptr(r.Float64()), OutcomeScore: ptr(r.Float64())}}
			}
			must[Recorded](t)(Record(input, f.deps()))
		}
		for len(ReadQueue(f.deps())) > 0 {
			before := len(f.service.seen())
			preview := PreviewNext(f.deps())
			if preview.Sample || preview.URL != f.service.server.URL+"/v1/outcomes" {
				t.Fatalf("%+v", preview)
			}
			// The command prints the indented form; it must mean exactly the compact body.
			printed := capture(func(io IO) { RunCommand(ctx, Command{Kind: "preview"}, io) }, f.deps())
			shown := printed[strings.Index(printed, "\n")+1:]
			if shown != preview.Body.Pretty()+"\n" {
				t.Fatal("the command printed something other than the preview")
			}
			// One batch: stop the flush after the first request by refusing the second.
			f.service.mu.Lock()
			f.service.status = 202
			f.service.mu.Unlock()
			must[Flushed](t)(Flush(ctx, f.deps()))
			sent := f.service.seen()[before]
			if sent.Body != preview.Body.JSON() {
				t.Fatalf("round %d: preview and send differ\n%s\n%s", round, preview.Body.JSON(), sent.Body)
			}
			if compact(t, shown) != sent.Body {
				t.Fatalf("round %d: what was printed is not what was sent", round)
			}
			break // later batches of the same flush were previewed by the loop's next rounds in other fixtures
		}
	}
}

func TestPreviewsALabelledSampleWhenNothingIsQueuedWithoutTouchingDiskOrNetwork(t *testing.T) {
	f := newFixture(t)
	preview := PreviewNext(f.with(map[string]string{}))
	if !preview.Sample || preview.URL != "" || len(preview.Body.Events) != 1 {
		t.Errorf("%+v", preview)
	}
	if problems := preview.Body.Events[0].Validate(); len(problems) > 0 {
		t.Error(problems)
	}
	if len(f.service.seen()) != 0 || len(files(t, f.dir)) != 0 {
		t.Error("touched disk or network")
	}
}

// Invariant: after any sequence of operations, including ones cut short, the state file is valid
// JSON readable by its owner alone, and so is the queue.
func TestStateFilesStayValidAndPrivateThroughAnySequence(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	f := newFixture(t)
	check := func(step string) {
		for _, name := range files(t, f.dir) {
			info, err := os.Stat(filepath.Join(f.dir, name))
			if err != nil {
				t.Fatal(err)
			}
			// Windows reports the read-only attribute through Perm, rather than the file's ACL.
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("after %s: %s is %o", step, name, info.Mode().Perm())
			}
		}
		if data, err := os.ReadFile(filepath.Join(f.dir, StateFile)); err == nil {
			if errs := compactErr(string(data)); errs != nil {
				t.Fatalf("after %s: outcomes.json is not JSON: %v", step, errs)
			}
		}
		if data, err := os.ReadFile(filepath.Join(f.dir, QueueFile)); err == nil {
			for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
				if _, problems := ParseEvent(line); len(problems) > 0 {
					t.Fatalf("after %s: queue line %q: %v", step, line, problems)
				}
			}
		}
	}
	for i := 0; i < 120; i++ {
		f.service.setStatus([]int{202, 202, 503, 404, 422, 204}[r.Intn(6)])
		step := ""
		switch r.Intn(7) {
		case 0:
			step = "on"
			must[State](t)(SetReporting(ctx, true, f.deps()))
		case 1:
			step = "off"
			must[State](t)(SetReporting(ctx, false, f.deps()))
		case 2, 3:
			step = "record"
			must[Recorded](t)(Record(task, f.deps()))
		case 4:
			step = "flush"
			must[Flushed](t)(Flush(ctx, f.deps()))
		case 5:
			step = "interrupted write"
			// A process killed between writing its temporary file and the rename leaves the temporary behind.
			_ = os.WriteFile(filepath.Join(f.dir, StateFile+".99999."+NewUUID()+".tmp"), []byte(`{"schemaVersion":1,"ena`), 0o600)
		case 6:
			step = "cancelled flush"
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, _ = Flush(cancelled, f.deps())
		}
		f.clock = f.clock.Add(7 * time.Hour)
		check(step)
	}
}

func TestStateFileIsWrittenAsTheTypeScriptEngineWritesIt(t *testing.T) {
	f := newFixture(t)
	on := must[State](t)(SetReporting(ctx, true, f.deps()))
	data, _ := os.ReadFile(filepath.Join(f.dir, StateFile))
	// {...fresh, enabled: true, grantedAt}: the new key lands last.
	want := "{\n  \"schemaVersion\": 1,\n  \"enabled\": true,\n  \"installId\": \"" + on.InstallID + "\",\n  \"pendingErasure\": [],\n  \"grantedAt\": \"2026-11-01T12:00:00.000Z\"\n}\n"
	if string(data) != want {
		t.Errorf("got %s", data)
	}
	f.service.setStatus(503)
	off := must[State](t)(SetReporting(ctx, false, f.deps()))
	data, _ = os.ReadFile(filepath.Join(f.dir, StateFile))
	want = "{\n  \"schemaVersion\": 1,\n  \"enabled\": false,\n  \"installId\": \"" + off.InstallID + "\",\n  \"pendingErasure\": [\n    \"" + on.InstallID + "\"\n  ]\n}\n"
	if string(data) != want {
		t.Errorf("got %s", data)
	}
}

func TestReadsAStateTheTypeScriptEngineWrote(t *testing.T) {
	f := newFixture(t)
	text := `{"schemaVersion":1,"enabled":true,"installId":"6f1c1f9e-6a43-4c55-9d0e-2b1b7d3f0a11","grantedAt":"2026-10-01T00:00:00.000Z","pendingErasure":["a",5,"b"],"backoff":{"failures":2,"nextAttemptAt":1793534460000}}`
	_ = os.WriteFile(filepath.Join(f.dir, StateFile), []byte(text), 0o600)
	state := ReadState(f.deps())
	if !state.Enabled || state.InstallID != "6f1c1f9e-6a43-4c55-9d0e-2b1b7d3f0a11" || state.GrantedAt != "2026-10-01T00:00:00.000Z" || strings.Join(state.PendingErasure, ",") != "a,b" || *state.Backoff != (Backoff{2, 1793534460000}) {
		t.Errorf("%+v", state)
	}
	// Enabled by hand without a consent date is not consent.
	_ = os.WriteFile(filepath.Join(f.dir, StateFile), []byte(`{"enabled":true,"installId":"nope"}`), 0o600)
	if state := ReadState(f.deps()); state.Enabled || !uuidV4.MatchString(state.InstallID) {
		t.Errorf("%+v", state)
	}
	for _, broken := range []string{"", "null", "[]", "{", `"on"`} {
		_ = os.WriteFile(filepath.Join(f.dir, StateFile), []byte(broken), 0o600)
		if state := ReadState(f.deps()); state.Enabled || !uuidV4.MatchString(state.InstallID) {
			t.Errorf("%q: %+v", broken, state)
		}
	}
}
