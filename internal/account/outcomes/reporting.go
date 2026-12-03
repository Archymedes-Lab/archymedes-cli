package outcomes

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chrisnkuno/friday-cli/internal/account/jsjson"
)

// Off unless the person ran `friday outcomes on`. When on, each finished task becomes one event
// appended to a bounded local queue, and the queue is sent in batches of at most 100 to
// ${ARCHYMEDES_OUTCOMES_URL}/v1/outcomes. There is no default URL: with the variable unset nothing
// ever leaves the machine. DO_NOT_TRACK, CI, a test run and ARCHYMEDES_TELEMETRY=off stop both
// recording and every network call, consent or not.
const (
	QueueLimit = 1_000
	BatchLimit = 100
	StateFile  = "outcomes.json"
	QueueFile  = "outcomes-queue.jsonl"

	requestTimeout = 5 * time.Second
	backoffBaseMs  = 30_000
	backoffCapMs   = 6 * 60 * 60 * 1_000
	lockWait       = 2 * time.Second
	lockStale      = 10 * time.Second
)

// Deps is what reporting needs from its caller.
type Deps struct {
	// Getenv is the environment: settings.json under the process environment.
	Getenv func(string) string
	// Dir is where outcomes.json and outcomes-queue.jsonl live: the config directory.
	Dir        string
	HTTP       *http.Client
	Now        func() time.Time
	AppVersion string
}

func (d Deps) env(key string) string {
	if d.Getenv == nil {
		return ""
	}
	return d.Getenv(key)
}

func (d Deps) now() time.Time {
	if d.Now == nil {
		return time.Now()
	}
	return d.Now()
}

func (d Deps) client() *http.Client {
	if d.HTTP == nil {
		return http.DefaultClient
	}
	return d.HTTP
}

func truthyOptOut(value string) bool {
	v := jsTrim(value)
	return v != "" && v != "0" && strings.ToLower(v) != "false"
}

// Blocked is why no outcome may be recorded or sent here, whatever the consent; "" when nothing stops it.
func Blocked(getenv func(string) string) string {
	if truthyOptOut(getenv("DO_NOT_TRACK")) {
		return "DO_NOT_TRACK is set"
	}
	if jsTrim(getenv("CI")) != "" {
		return "running in CI"
	}
	switch strings.ToLower(jsTrim(getenv("ARCHYMEDES_TELEMETRY"))) {
	case "off", "0", "false", "no":
		return "telemetry is off (ARCHYMEDES_TELEMETRY=off or a test run)"
	}
	if getenv("NODE_ENV") == "test" {
		return "telemetry is off (ARCHYMEDES_TELEMETRY=off or a test run)"
	}
	return ""
}

// Endpoint is the service's base URL from ARCHYMEDES_OUTCOMES_URL, or "": there is deliberately no
// built-in default. https only, except for this computer.
func Endpoint(getenv func(string) string) string {
	raw := jsTrim(getenv("ARCHYMEDES_OUTCOMES_URL"))
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return ""
	}
	u.Scheme = strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if u.Scheme != "https" && !(loopback && u.Scheme == "http") {
		return ""
	}
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	u.Host = host
	if port != "" {
		u.Host += ":" + port
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return strings.TrimRight(u.String(), "/")
}

// Backoff is the wait after failed sends.
type Backoff struct {
	Failures      float64
	NextAttemptAt float64 // milliseconds since the epoch
}

// State is outcomes.json.
type State struct {
	Enabled bool
	// InstallID is per-install, random, never an account id; rotated by `off`.
	InstallID string
	// GrantedAt is when consent was given; "" when it was not.
	GrantedAt string
	// PendingErasure are install ids whose erasure was asked for but not yet confirmed by the service.
	PendingErasure []string
	Backoff        *Backoff

	// grantedLast keeps the key order the TypeScript engine writes when consent is new.
	grantedLast bool
}

var installIDPattern = regexp.MustCompile(`^[0-9a-f-]{36}$`)

func (s State) json() string {
	o := jsjson.NewObject("schemaVersion", 1, "enabled", s.Enabled, "installId", s.InstallID)
	if s.GrantedAt != "" && !s.grantedLast {
		o.Set("grantedAt", s.GrantedAt)
	}
	pending := make([]any, len(s.PendingErasure))
	for i, id := range s.PendingErasure {
		pending[i] = id
	}
	o.Set("pendingErasure", pending)
	if s.Backoff != nil {
		o.Set("backoff", jsjson.NewObject("failures", s.Backoff.Failures, "nextAttemptAt", s.Backoff.NextAttemptAt))
	}
	if s.GrantedAt != "" && s.grantedLast {
		o.Set("grantedAt", s.GrantedAt)
	}
	return jsjson.Stringify(o, "  ") + "\n"
}

// ReadState is outcomes.json; a missing or broken file is reporting off under a new install id.
func ReadState(deps Deps) State {
	fresh := State{InstallID: NewUUID(), PendingErasure: []string{}}
	data, err := os.ReadFile(filepath.Join(deps.Dir, StateFile))
	if err != nil {
		return fresh
	}
	parsed, err := jsjson.ParseObject(string(data))
	if err != nil {
		return fresh
	}
	state := fresh
	if id, ok := parsed.String("installId"); ok && installIDPattern.MatchString(id) {
		state.InstallID = id
	}
	granted, hasGranted := parsed.String("grantedAt")
	if hasGranted {
		// An empty grantedAt is kept on file but is not consent to send under.
		state.GrantedAt = granted
	}
	enabled, _ := parsed.Get("enabled")
	state.Enabled = enabled == true && hasGranted
	if raw, _ := parsed.Get("pendingErasure"); raw != nil {
		if list, ok := raw.([]any); ok {
			for _, item := range list {
				if id, ok := item.(string); ok {
					state.PendingErasure = append(state.PendingErasure, id)
				}
			}
		}
	}
	if raw, _ := parsed.Get("backoff"); raw != nil {
		if b, ok := raw.(*jsjson.Object); ok {
			failures, okF := b.Get("failures")
			next, okN := b.Get("nextAttemptAt")
			f, isF := failures.(float64)
			n, isN := next.(float64)
			if okF && okN && isF && isN {
				state.Backoff = &Backoff{Failures: f, NextAttemptAt: n}
			}
		}
	}
	return state
}

// atomicWrite replaces file in one rename, readable by its owner alone.
func atomicWrite(file, content string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	temporary := file + "." + strconv.Itoa(os.Getpid()) + "." + NewUUID() + ".tmp"
	if err := os.WriteFile(temporary, []byte(content), 0o600); err != nil {
		return err
	}
	_ = os.Chmod(temporary, 0o600)
	if err := os.Rename(temporary, file); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

func writeState(deps Deps, state State) error {
	return atomicWrite(filepath.Join(deps.Dir, StateFile), state.json())
}

// ReadQueue is the queued events, oldest first. A line that is torn, or that the contract refuses,
// is dropped rather than sent; a model id queued under an older rule is re-checked under this one.
func ReadQueue(deps Deps) []Event {
	data, err := os.ReadFile(filepath.Join(deps.Dir, QueueFile))
	if err != nil {
		return nil
	}
	var events []Event
	for _, line := range strings.Split(string(data), "\n") {
		if jsTrim(line) == "" {
			continue
		}
		event, problems := ParseEvent(line)
		if len(problems) > 0 {
			continue
		}
		events = append(events, scrubModel(event))
	}
	if len(events) > QueueLimit {
		events = events[len(events)-QueueLimit:]
	}
	return events
}

func scrubModel(event Event) Event {
	model, ok := event.Feature("model")
	name, isString := model.(string)
	if !ok || !isString || IsPublicModelID(name) {
		return event
	}
	object := event.object.Clone()
	object.Set("features", event.Features().Clone().Set("model", "custom"))
	return Event{object: object}
}

func writeQueue(deps Deps, events []Event) error {
	file := filepath.Join(deps.Dir, QueueFile)
	if len(events) == 0 {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	var b strings.Builder
	for _, event := range events {
		b.WriteString(event.JSON())
		b.WriteByte('\n')
	}
	return atomicWrite(file, b.String())
}

// withQueueLock runs fn holding the queue's lock, so a flush rewriting the queue never discards an
// event another process appended between its read and its write. The lock is a file made
// exclusively; one older than ten seconds belongs to a process that died and is broken. If it
// cannot be taken within two seconds, fn runs anyway: a slow lock must not cost an event.
func withQueueLock(deps Deps, fn func() error) error {
	lock := filepath.Join(deps.Dir, QueueFile+".lock")
	_ = os.MkdirAll(filepath.Dir(lock), 0o700)
	deadline := time.Now().Add(lockWait)
	owned := false
	for {
		f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_ = f.Close()
			owned = true
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			break
		}
		info, statErr := os.Stat(lock)
		if statErr != nil {
			continue
		}
		if time.Since(info.ModTime()) > lockStale {
			_ = os.Remove(lock)
			continue
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if owned {
		defer os.Remove(lock)
	}
	return fn()
}

// SetReporting is `friday outcomes on|off`. Off also requests erasure of everything sent under the
// install id, clears the queue and rotates the id, so nothing reported later joins what came before.
func SetReporting(ctx context.Context, enabled bool, deps Deps) (State, error) {
	current := ReadState(deps)
	if enabled {
		next := current
		next.Enabled = true
		if !(current.Enabled && current.GrantedAt != "") {
			next.grantedLast = current.GrantedAt == ""
			next.GrantedAt = ISOTime(deps.now())
		}
		return next, writeState(deps, next)
	}
	next := State{InstallID: NewUUID(), PendingErasure: append([]string{}, current.PendingErasure...)}
	known := false
	for _, id := range next.PendingErasure {
		known = known || id == current.InstallID
	}
	if !known {
		next.PendingErasure = append(next.PendingErasure, current.InstallID)
	}
	next.PendingErasure = unique(next.PendingErasure)
	if err := writeState(deps, next); err != nil {
		return next, err
	}
	if err := withQueueLock(deps, func() error { return writeQueue(deps, nil) }); err != nil {
		return next, err
	}
	next.PendingErasure = sendErasures(ctx, deps, next)
	return next, nil
}

func unique(ids []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// do is one request with the five-second limit; the response body is not read.
func do(ctx context.Context, client *http.Client, method, target, body string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var reader *strings.Reader
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if body != "" {
		reader = strings.NewReader(body)
		req, err = http.NewRequestWithContext(ctx, method, target, reader)
	}
	if err != nil {
		return 0, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = res.Body.Close()
	return res.StatusCode, nil
}

// sendErasures delivers pending erasure requests; it returns (and saves) the ones still pending.
func sendErasures(ctx context.Context, deps Deps, state State) []string {
	endpoint := Endpoint(deps.env)
	if len(state.PendingErasure) == 0 || endpoint == "" || Blocked(deps.env) != "" {
		return state.PendingErasure
	}
	remaining := []string{}
	for _, installID := range state.PendingErasure {
		status, err := do(ctx, deps.client(), http.MethodDelete, endpoint+"/v1/outcomes/install/"+url.PathEscape(installID), "")
		// 404: nothing was ever stored under it, which is what erasure wants.
		if err != nil || !(status >= 200 && status < 300 || status == 404) {
			remaining = append(remaining, installID)
		}
	}
	if len(remaining) != len(state.PendingErasure) {
		latest := ReadState(deps)
		latest.PendingErasure = remaining
		_ = writeState(deps, latest)
	}
	return remaining
}

// Recorded is what Record did with a task.
type Recorded string

const (
	RecordedOff     Recorded = "off"
	RecordedBlocked Recorded = "blocked"
	RecordedQueued  Recorded = "queued"
	RecordedInvalid Recorded = "invalid"
)

// Record appends the task's event to the local queue when reporting is on and nothing forbids it.
func Record(input TaskInput, deps Deps) (Recorded, error) {
	if Blocked(deps.env) != "" {
		return RecordedBlocked, nil
	}
	state := ReadState(deps)
	if !state.Enabled || state.GrantedAt == "" {
		return RecordedOff, nil
	}
	event := Build(input, Context{InstallID: state.InstallID, GrantedAt: state.GrantedAt, AppVersion: deps.AppVersion, Now: deps.now()})
	if len(event.Validate()) > 0 {
		return RecordedInvalid, nil
	}
	// Appended, not rewritten: a task end costs one small write however long the queue is. The
	// bound (oldest out first) is applied exactly on read and compacted on disk once the file is
	// clearly past it.
	file := filepath.Join(deps.Dir, QueueFile)
	line := event.JSON() + "\n"
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return RecordedQueued, err
	}
	err := withQueueLock(deps, func() error {
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(line)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if info, statErr := os.Stat(file); statErr == nil && float64(info.Size()) > float64(len(line))*QueueLimit*1.25 {
			return writeQueue(deps, ReadQueue(deps))
		}
		return nil
	})
	return RecordedQueued, err
}

// Flushed is what Flush did: "off", "blocked", "no-url", "backoff", "empty", "sent" or "failed".
type Flushed struct {
	Status string
	Sent   int
}

// nextBatch is the oldest events that fit one request: at most 100, and at most 64 KiB.
func nextBatch(queue []Event) Batch {
	batch := Batch{Events: []Event{}}
	size := len(`{"events":[]}`)
	for i, event := range queue {
		if i >= BatchLimit {
			break
		}
		n := len(event.JSON())
		if len(batch.Events) > 0 {
			n++
			if size+n > MaxBatchBytes {
				break
			}
		}
		batch.Events = append(batch.Events, event)
		size += n
	}
	return batch
}

// Flush sends what is queued, oldest first, in batches; it backs off on failure (30 s doubling, to
// six hours).
func Flush(ctx context.Context, deps Deps) (Flushed, error) {
	if Blocked(deps.env) != "" {
		return Flushed{Status: "blocked"}, nil
	}
	endpoint := Endpoint(deps.env)
	state := ReadState(deps)
	if len(state.PendingErasure) > 0 && endpoint != "" {
		state.PendingErasure = sendErasures(ctx, deps, state)
	}
	if !state.Enabled {
		return Flushed{Status: "off"}, nil
	}
	if endpoint == "" {
		return Flushed{Status: "no-url"}, nil
	}
	now := float64(deps.now().UnixMilli())
	if state.Backoff != nil && now < state.Backoff.NextAttemptAt {
		return Flushed{Status: "backoff"}, nil
	}

	// A redirect is refused, never followed: the body goes to the address the person was shown.
	client := *deps.client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	sent := 0
	for {
		queue := ReadQueue(deps)
		if len(queue) == 0 {
			break
		}
		batch := nextBatch(queue)
		status, err := do(ctx, &client, http.MethodPost, endpoint+"/v1/outcomes", batch.JSON())
		// Only a rejection of the batch's own content (bad request, too large, unprocessable) means
		// it will never be accepted: drop it. Any other failure is about the service, not the data,
		// so the events stay queued and the send is retried later.
		ok := err == nil && (status >= 200 && status < 300 || status == 400 || status == 413 || status == 422)
		if !ok {
			failures := 1.0
			if state.Backoff != nil {
				failures = state.Backoff.Failures + 1
			}
			wait := backoffBaseMs * pow2(failures-1)
			if wait > backoffCapMs {
				wait = backoffCapMs
			}
			latest := ReadState(deps)
			latest.Backoff = &Backoff{Failures: failures, NextAttemptAt: now + wait}
			return Flushed{Status: "failed", Sent: sent}, writeState(deps, latest)
		}
		// Remove exactly what was sent, keeping anything appended while the request was in flight.
		sentIDs := map[string]bool{}
		for _, event := range batch.Events {
			sentIDs[event.ID()] = true
		}
		if err := withQueueLock(deps, func() error {
			var left []Event
			for _, event := range ReadQueue(deps) {
				if !sentIDs[event.ID()] {
					left = append(left, event)
				}
			}
			return writeQueue(deps, left)
		}); err != nil {
			return Flushed{Status: "failed", Sent: sent}, err
		}
		sent += len(batch.Events)
	}
	if state.Backoff != nil {
		latest := ReadState(deps)
		latest.Backoff = nil
		if err := writeState(deps, latest); err != nil {
			return Flushed{Status: "sent", Sent: sent}, err
		}
	}
	if sent > 0 {
		return Flushed{Status: "sent", Sent: sent}, nil
	}
	return Flushed{Status: "empty"}, nil
}

func pow2(n float64) float64 {
	out := 1.0
	for ; n > 0 && out < backoffCapMs; n-- {
		out *= 2
	}
	return out
}

// Report records then flushes, for a task end. It never fails the caller, which need not wait for it.
func Report(ctx context.Context, input TaskInput, deps Deps) {
	defer func() { _ = recover() }()
	// "off" flushes too: a flush delivers erasure requests first, and one that could not be
	// delivered when reporting was turned off is otherwise never retried.
	recorded, err := Record(input, deps)
	if err == nil && (recorded == RecordedQueued || recorded == RecordedOff) {
		_, _ = Flush(ctx, deps)
	}
}

// Preview is what `friday outcomes preview` shows.
type Preview struct {
	// URL is where the body would go; "" when ARCHYMEDES_OUTCOMES_URL is not set.
	URL string
	// Sample is true when nothing is queued and the body is a representative event.
	Sample bool
	Body   Batch
}

// PreviewNext is the exact body the next flush would POST. With nothing queued, a sample event
// built from a representative task, labelled as such. It reads only; it never writes or sends.
func PreviewNext(deps Deps) Preview {
	preview := Preview{}
	if endpoint := Endpoint(deps.env); endpoint != "" {
		preview.URL = endpoint + "/v1/outcomes"
	}
	if queue := ReadQueue(deps); len(queue) > 0 {
		preview.Body = nextBatch(queue)
		return preview
	}
	state := ReadState(deps)
	now := deps.now()
	granted := state.GrantedAt
	if granted == "" {
		granted = ISOTime(now)
	}
	zero, elapsed, cost := 0.0, 48_000.0, 420.0
	event := Build(
		TaskInput{Engine: "archymedes", Provider: "anthropic", Model: "claude-sonnet-4.5", Effort: "medium", Status: "completed", ToolCalls: 6, Iterations: 4, Repairs: &zero, ElapsedMs: &elapsed, ActualModelRwf: &cost},
		Context{InstallID: state.InstallID, GrantedAt: granted, AppVersion: deps.AppVersion, Now: now},
	)
	preview.Sample = true
	preview.Body = Batch{Events: []Event{event}}
	return preview
}
