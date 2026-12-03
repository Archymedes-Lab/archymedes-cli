package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The E2B provider speaks E2B's HTTP APIs directly, with the standard library alone. The wire
// protocol is the one the `e2b` npm SDK (2.62.2) uses, read from its compiled source:
//
//   - a control API (https://api.<domain>, header X-API-KEY) that creates, connects to, pauses,
//     kills and lists sandboxes;
//   - envd, the daemon inside each sandbox (https://49983-<sandbox id>.<domain>, header
//     X-Access-Token), which serves files over plain HTTP (/files) and processes over the Connect
//     protocol (/process.Process/Start, JSON, server-streaming).

const (
	e2bDomain = "e2b.app"
	// EnvdPort is the port envd listens on inside every E2B sandbox.
	EnvdPort = 49983
	// requestTimeout bounds one HTTP request, and the wait for a command to report that it
	// started. It is the SDK's requestTimeoutMs.
	requestTimeout = 60 * time.Second
	// keepalivePing asks envd for a keepalive event this often, in seconds, so a quiet command
	// does not look like a dead connection to a proxy on the way.
	keepalivePing = "50"
	// maxFrame is the largest Connect message read from envd.
	maxFrame = 16 << 20
	// maxAPIBody is the most of a control API or error response that is read.
	maxAPIBody = 8 << 20
)

// E2BOptions is how an E2B provider is made.
type E2BOptions struct {
	// APIKey is the E2B_API_KEY. Required.
	APIKey string
	// Templates maps a Request's template ("coding") to an E2B template; "base" for any it
	// does not name.
	Templates map[string]string
	// AllowInternet lets the sandbox reach the internet; without it the sandbox has none.
	AllowInternet bool
	// Client makes every HTTP request. Nil means http.DefaultClient.
	Client *http.Client
	// APIURL is the control API's base URL, "https://api.<Domain>" when empty.
	APIURL string
	// Domain is E2B's domain, "e2b.app" when empty.
	Domain string
	// EnvdURL is the base URL of the daemon inside a sandbox. Nil means
	// "https://<port>-<sandbox id>.<domain>", with the domain the control API names for that
	// sandbox, or Domain.
	EnvdURL func(sandboxID string, port int) string
}

// E2B is a remote sandbox at E2B: secure, with a bounded lifetime, and argv-only commands. It is
// the port of packages/core/src/providers/e2b.ts.
type E2B struct {
	options E2BOptions
	client  *http.Client
	api     string

	// handles is one connection per sandbox, reused: connecting costs a round trip, and a search
	// that reads files one at a time would otherwise pay it per file.
	mu      sync.Mutex
	handles map[string]*handle
}

// connection is what is needed to reach the daemon inside one sandbox.
type connection struct {
	id      string
	base    string
	token   string
	version string
}

type handle struct {
	ready chan struct{}
	conn  connection
	err   error
}

// NewE2B returns an E2B provider, or an error when it has no API key.
func NewE2B(options E2BOptions) (*E2B, error) {
	if strings.TrimSpace(options.APIKey) == "" {
		return nil, errors.New("E2B_API_KEY is required")
	}
	e := &E2B{options: options, client: options.Client, handles: map[string]*handle{}}
	if e.client == nil {
		e.client = http.DefaultClient
	}
	if e.options.Domain == "" {
		e.options.Domain = e2bDomain
	}
	e.api = strings.TrimRight(options.APIURL, "/")
	if e.api == "" {
		e.api = "https://api." + e.options.Domain
	}
	return e, nil
}

// Kind is "e2b".
func (e *E2B) Kind() string { return "e2b" }

// sandboxID is what an E2B sandbox id may be. An id becomes part of a URL's path and of a host
// name, so nothing else is let through.
var sandboxID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func checkSandbox(id string) error {
	if !sandboxID.MatchString(id) {
		return fmt.Errorf("not an E2B sandbox id: %q", id)
	}
	return nil
}

// --- the control API ---

// call makes one control API request and returns its status, headers and body.
func (e *E2B) call(ctx context.Context, method, path string, query url.Values, body any) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	target := e.api + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	request.Header.Set("X-API-KEY", e.options.APIKey)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := e.client.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAPIBody))
	if err != nil {
		return 0, nil, nil, err
	}
	return response.StatusCode, response.Header, data, nil
}

// messageOf is the message of an error response: its JSON body's `message`, else its text, else
// the status in words.
func messageOf(status int, body []byte) string {
	var parsed struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		return parsed.Message
	}
	if text := strings.TrimSpace(string(body)); text != "" {
		return text
	}
	return http.StatusText(status)
}

func success(status int) bool { return status >= 200 && status < 300 }

// apiError words a control API failure as the SDK does.
func apiError(status int, body []byte) error {
	message := messageOf(status, body)
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("unauthorized, please check your credentials: %s", message)
	case http.StatusTooManyRequests:
		return fmt.Errorf("rate limit exceeded, please try again later: %s", message)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("service temporarily unavailable, please retry: %s", message)
	}
	return fmt.Errorf("%d: %s", status, message)
}

// sandboxInfo is the control API's answer to creating or connecting to a sandbox.
type sandboxInfo struct {
	SandboxID       string `json:"sandboxID"`
	Domain          string `json:"domain"`
	EnvdVersion     string `json:"envdVersion"`
	EnvdAccessToken string `json:"envdAccessToken"`
}

func (e *E2B) connection(info sandboxInfo, id string) connection {
	c := connection{id: id, token: info.EnvdAccessToken, version: info.EnvdVersion}
	if e.options.EnvdURL != nil {
		c.base = e.options.EnvdURL(id, EnvdPort)
	} else {
		domain := info.Domain
		if domain == "" {
			domain = e.options.Domain
		}
		c.base = fmt.Sprintf("https://%d-%s.%s", EnvdPort, id, domain)
	}
	c.base = strings.TrimRight(c.base, "/")
	return c
}

// seconds is a lifetime as the control API takes it: whole seconds, rounded up.
func seconds(d time.Duration) int { return int(math.Ceil(d.Seconds())) }

// Create starts a sandbox from the request's template, with no internet unless it is allowed,
// and records the task and the template on it so its owner can be found (see ListOwned).
func (e *E2B) Create(ctx context.Context, request Request) (string, error) {
	lifetime, err := checkRuntime(request)
	if err != nil {
		return "", err
	}
	template := e.options.Templates[request.template()]
	if template == "" {
		template = "base"
	}
	status, _, body, err := e.call(ctx, http.MethodPost, "/v2/sandboxes", nil, map[string]any{
		"templateID":            template,
		"timeout":               lifetime,
		"metadata":              map[string]string{"taskId": request.TaskID, "purpose": request.template()},
		"secure":                true,
		"allow_internet_access": e.options.AllowInternet,
	})
	if err != nil {
		return "", err
	}
	if !success(status) {
		return "", apiError(status, body)
	}
	var info sandboxInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return "", fmt.Errorf("E2B answered the new sandbox with something unreadable: %w", err)
	}
	if err := checkSandbox(info.SandboxID); err != nil {
		return "", err
	}
	if info.EnvdVersion != "" && compareVersions(info.EnvdVersion, "0.1.0") < 0 {
		_ = e.Stop(ctx, info.SandboxID)
		return "", errors.New("the E2B template is too old for this client, rebuild it")
	}
	return info.SandboxID, nil
}

// connect asks the control API for a sandbox's connection details, resuming it if it is paused.
// The lifetime is only ever extended by this, never cut.
func (e *E2B) connect(ctx context.Context, id string, lifetime time.Duration) (connection, error) {
	status, _, body, err := e.call(ctx, http.MethodPost, "/v2/sandboxes/"+url.PathEscape(id)+"/connect", nil, map[string]any{"timeout": seconds(lifetime)})
	if err != nil {
		return connection{}, err
	}
	if status == http.StatusNotFound {
		return connection{}, fmt.Errorf("paused sandbox %s not found", id)
	}
	if !success(status) {
		return connection{}, apiError(status, body)
	}
	var info sandboxInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return connection{}, fmt.Errorf("E2B answered the connection with something unreadable: %w", err)
	}
	return e.connection(info, id), nil
}

// handle is the sandbox's shared connection, made on first use. A connection that could not be
// made is not kept, or the sandbox would be unusable from then on.
func (e *E2B) handle(ctx context.Context, id string, lifetime time.Duration) (connection, error) {
	for {
		e.mu.Lock()
		h, waiting := e.handles[id]
		if !waiting {
			h = &handle{ready: make(chan struct{})}
			e.handles[id] = h
		}
		e.mu.Unlock()
		if !waiting {
			h.conn, h.err = e.connect(ctx, id, lifetime)
			if h.err != nil {
				e.drop(id, h)
			}
			close(h.ready)
			return h.conn, h.err
		}
		select {
		case <-h.ready:
		case <-ctx.Done():
			return connection{}, ctx.Err()
		}
		if h.err == nil {
			return h.conn, nil
		}
		// Whoever was connecting failed, perhaps only because its own caller gave up. Try here.
		if ctx.Err() != nil {
			return connection{}, ctx.Err()
		}
	}
}

// drop forgets a sandbox's connection: the one given, or whichever it has when h is nil.
func (e *E2B) drop(id string, h *handle) {
	e.mu.Lock()
	if current, found := e.handles[id]; found && (h == nil || current == h) {
		delete(e.handles, id)
	}
	e.mu.Unlock()
}

// disconnected is the wording of an error worth one silent retry: the TypeScript provider's list,
// and what Go's HTTP client says for the same events.
var disconnected = regexp.MustCompile(`(?i)not found|terminated|disconnect|ECONNRESET|socket hang up|closed|unavailable|timeout|connection reset|broken pipe|EOF|deadline exceeded`)

func looksDisconnected(err error) bool {
	return err != nil && disconnected.MatchString(err.Error())
}

// withHandle runs an operation on the sandbox's shared connection, reconnecting once if the
// connection looks to have gone. It does not retry for a caller that has given up, nor a command
// that ran out of its own time: that one would only run out of it again.
func (e *E2B) withHandle(ctx context.Context, id string, lifetime time.Duration, operation func(connection) error) error {
	conn, err := e.handle(ctx, id, lifetime)
	if err == nil {
		err = operation(conn)
	}
	if err == nil {
		return nil
	}
	var rpc *rpcError
	if ctx.Err() != nil || !looksDisconnected(err) || (errors.As(err, &rpc) && rpc.code == "deadline_exceeded") {
		return err
	}
	e.drop(id, nil)
	conn, err = e.handle(ctx, id, lifetime)
	if err != nil {
		return err
	}
	return operation(conn)
}

// Suspend pauses the sandbox keeping its files only. A memory snapshot would cost seconds per
// gigabyte on every step, to restore processes the next step never inherits.
func (e *E2B) Suspend(ctx context.Context, id string) error {
	if err := checkSandbox(id); err != nil {
		return err
	}
	// The connection cannot outlive the pause, and a stale one would be handed to the next step.
	e.drop(id, nil)
	status, _, body, err := e.call(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/pause", nil, map[string]any{"memory": false})
	if err != nil {
		return err
	}
	switch {
	case status == http.StatusNotFound:
		return fmt.Errorf("sandbox %s not found", id)
	case status == http.StatusConflict: // already paused
		return nil
	case !success(status):
		return apiError(status, body)
	}
	return nil
}

// Stop kills the sandbox. One that is already gone is not an error.
func (e *E2B) Stop(ctx context.Context, id string) error {
	if err := checkSandbox(id); err != nil {
		return err
	}
	e.drop(id, nil)
	status, _, body, err := e.call(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || success(status) {
		return nil
	}
	return apiError(status, body)
}

// Owned is a sandbox this system created.
type Owned struct {
	ID string
	// StartedAt is the zero time when E2B did not say.
	StartedAt time.Time
}

// maxListPages bounds ListOwned against an API that never stops naming a next page.
const maxListPages = 100

// ListOwned is the sandboxes this system created, running or paused. The `purpose` written at
// creation is the only mark of ownership: an account is shared with other projects, and reaping
// what this system did not create would destroy someone else's work.
func (e *E2B) ListOwned(ctx context.Context) ([]Owned, error) {
	var owned []Owned
	token := ""
	for page := 0; page < maxListPages; page++ {
		query := url.Values{}
		if token != "" {
			query.Set("nextToken", token)
		}
		status, header, body, err := e.call(ctx, http.MethodGet, "/v2/sandboxes", query, nil)
		if err != nil {
			return nil, err
		}
		if !success(status) {
			return nil, apiError(status, body)
		}
		var listed []struct {
			SandboxID string         `json:"sandboxID"`
			StartedAt string         `json:"startedAt"`
			Metadata  map[string]any `json:"metadata"`
		}
		if err := json.Unmarshal(body, &listed); err != nil {
			return nil, fmt.Errorf("E2B answered the list with something unreadable: %w", err)
		}
		for _, item := range listed {
			if _, labelled := item.Metadata["purpose"].(string); !labelled || item.SandboxID == "" {
				continue
			}
			started, _ := time.Parse(time.RFC3339Nano, item.StartedAt)
			owned = append(owned, Owned{ID: item.SandboxID, StartedAt: started})
		}
		if token = header.Get("X-Next-Token"); token == "" {
			break
		}
	}
	return owned, nil
}

// --- envd: files ---

// envd makes a request to the daemon inside a sandbox, with the headers every such request has.
func (e *E2B) envd(ctx context.Context, conn connection, method, path string, query url.Values, body io.Reader, header http.Header) (*http.Response, error) {
	target := conn.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	for name, values := range header {
		request.Header[name] = values
	}
	request.Header.Set("E2b-Sandbox-Id", conn.id)
	request.Header.Set("E2b-Sandbox-Port", strconv.Itoa(EnvdPort))
	if conn.token != "" {
		request.Header.Set("X-Access-Token", conn.token)
	}
	return e.client.Do(request)
}

// legacyUser is the user an envd older than 0.4.0 must be told; a newer one has its own default.
func legacyUser(conn connection) string {
	if conn.version != "" && compareVersions(conn.version, "0.4.0") < 0 {
		return "user"
	}
	return ""
}

func fileQuery(conn connection, path string) url.Values {
	query := url.Values{"path": {path}}
	if user := legacyUser(conn); user != "" {
		query.Set("username", user)
	}
	return query
}

// unavailable words a 502 from the proxy in front of envd, which answers when the sandbox is
// gone or its daemon cannot be reached.
func unavailable(message string) string {
	switch {
	case strings.Contains(message, "was not found"):
		return message + ": the sandbox was killed or reached its timeout"
	case strings.Contains(message, "port is not open"):
		return message + ": the sandbox is running but the daemon inside it could not be reached"
	}
	return message + ": the sandbox could not be reached and its state is unknown"
}

// envdError words a failed file request as the SDK does.
func envdError(response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, maxAPIBody))
	message := messageOf(response.StatusCode, body)
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusInsufficientStorage:
		return errors.New(message)
	case http.StatusTooManyRequests:
		return fmt.Errorf("%s: the requests are being rate limited", message)
	case http.StatusBadGateway:
		return errors.New(unavailable(message))
	}
	return fmt.Errorf("%d: %s", response.StatusCode, message)
}

// WriteFile uploads the file as the one part of a multipart form, which makes its folders.
func (e *E2B) WriteFile(ctx context.Context, id, path string, content []byte) error {
	if err := ValidateFile(path, content); err != nil {
		return err
	}
	if err := checkSandbox(id); err != nil {
		return err
	}
	return e.withHandle(ctx, id, 30*time.Second, func(conn connection) error {
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		var form bytes.Buffer
		writer := multipart.NewWriter(&form)
		part, err := writer.CreateFormFile("file", path)
		if err != nil {
			return err
		}
		if _, err := part.Write(content); err != nil {
			return err
		}
		if err := writer.Close(); err != nil {
			return err
		}
		response, err := e.envd(ctx, conn, http.MethodPost, "/files", fileQuery(conn, path), &form, http.Header{"Content-Type": {writer.FormDataContentType()}})
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if !success(response.StatusCode) {
			return envdError(response)
		}
		var written []json.RawMessage
		body, err := io.ReadAll(io.LimitReader(response.Body, maxAPIBody))
		if err != nil {
			return err
		}
		if json.Unmarshal(body, &written) != nil || len(written) == 0 {
			return errors.New("expected to receive information about the written file")
		}
		return nil
	})
}

// ReadFile downloads the file's bytes.
func (e *E2B) ReadFile(ctx context.Context, id, path string) ([]byte, error) {
	if err := ValidateFile(path, nil); err != nil {
		return nil, err
	}
	if err := checkSandbox(id); err != nil {
		return nil, err
	}
	var content []byte
	err := e.withHandle(ctx, id, 30*time.Second, func(conn connection) error {
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		response, err := e.envd(ctx, conn, http.MethodGet, "/files", fileQuery(conn, path), nil, nil)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if !success(response.StatusCode) {
			return envdError(response)
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, ReadLimit+1))
		if err != nil {
			return err
		}
		if len(data) > ReadLimit {
			return fmt.Errorf("path '%s' is larger than the %d-byte read limit", path, ReadLimit)
		}
		content = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	return content, nil
}

// --- envd: processes, over the Connect protocol ---

// quoteArgument is one argument in POSIX single quotes, so the shell E2B runs commands through
// reads it as that argument and nothing else.
func quoteArgument(argument string) string {
	return "'" + strings.ReplaceAll(argument, "'", `'"'"'`) + "'"
}

// serialize is the command line E2B is sent: the program, then each argument quoted.
func serialize(command Command) string {
	parts := make([]string, 0, len(command.Args)+1)
	parts = append(parts, command.Program)
	for _, argument := range command.Args {
		parts = append(parts, quoteArgument(argument))
	}
	return strings.Join(parts, " ")
}

// Connect frames a stream as envelopes: one byte of flags, the message's length as four bytes
// big-endian, then the message.
const (
	flagCompressed = 0b01
	flagEndStream  = 0b10
)

func envelope(flags byte, message []byte) []byte {
	out := make([]byte, 5, 5+len(message))
	out[0] = flags
	binary.BigEndian.PutUint32(out[1:], uint32(len(message)))
	return append(out, message...)
}

// readEnvelope reads one envelope. io.EOF means the stream ended between envelopes;
// io.ErrUnexpectedEOF that it ended inside one. A message longer than limit is refused unread.
func readEnvelope(r io.Reader, limit int) (flags byte, message []byte, err error) {
	var prefix [5]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(prefix[1:])
	if uint64(length) > uint64(limit) {
		return 0, nil, fmt.Errorf("a %d-byte message from the sandbox is above the %d-byte limit", length, limit)
	}
	// Read through a buffer that grows with what arrives, so a stream that declares a large
	// message and then ends does not cost that much memory.
	var buffer bytes.Buffer
	if _, err := io.CopyN(&buffer, r, int64(length)); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return prefix[0], buffer.Bytes(), nil
}

// rpcError is an error envd, or the proxy in front of it, reported for a process request.
type rpcError struct {
	code    string
	message string
}

func (r *rpcError) Error() string {
	text := "[" + r.code + "] " + r.message
	switch r.code {
	case "unavailable":
		return unavailable(text)
	case "deadline_exceeded":
		return text + ": the command ran longer than its timeout"
	}
	return text
}

// codeOfStatus is the Connect code for an HTTP status that came with no Connect error.
func codeOfStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "internal"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "permission_denied"
	case http.StatusNotFound:
		return "unimplemented"
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "unavailable"
	}
	return "unknown"
}

// processEvent is one message of the Start stream, as protobuf's JSON mapping writes it.
type processEvent struct {
	Event struct {
		Start *struct {
			PID uint32 `json:"pid"`
		} `json:"start"`
		Data *struct {
			Stdout string `json:"stdout"`
			Stderr string `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode      *int `json:"exitCode"`
			ExitCodeSnake *int `json:"exit_code"`
		} `json:"end"`
		Keepalive *struct{} `json:"keepalive"`
	} `json:"event"`
}

// decodeBytes reads a protobuf JSON `bytes` value: base64, standard or URL-safe, padded or not.
func decodeBytes(text string) ([]byte, error) {
	text = strings.TrimRight(text, "=")
	if strings.ContainsAny(text, "-_") {
		return base64.RawURLEncoding.DecodeString(text)
	}
	return base64.RawStdEncoding.DecodeString(text)
}

// Run runs one program. E2B runs every command through `/bin/bash -l -c <line>`, so the argv is
// sent as one line with each argument in single quotes: no argument can be read as shell syntax.
func (e *E2B) Run(ctx context.Context, id string, command Command) (Result, error) {
	if err := ValidateCommand(command); err != nil {
		return Result{}, err
	}
	if err := checkSandbox(id); err != nil {
		return Result{}, err
	}
	cwd := command.Cwd
	if cwd == "" {
		cwd = Root
	}
	line := serialize(command)
	var result Result
	err := e.withHandle(ctx, id, command.Timeout+5*time.Second, func(conn connection) error {
		var err error
		result, err = e.start(ctx, conn, line, cwd, command.Timeout)
		return err
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

// start runs one command line and reads its events until it ends.
func (e *E2B) start(ctx context.Context, conn connection, line, cwd string, timeout time.Duration) (Result, error) {
	message, err := json.Marshal(map[string]any{
		"process": map[string]any{"cmd": "/bin/bash", "args": []string{"-l", "-c", line}, "cwd": cwd},
		"stdin":   false,
	})
	if err != nil {
		return Result{}, err
	}
	// envd enforces the command's timeout (Connect-Timeout-Ms); this is only so that a daemon
	// that stops answering cannot hold the caller for ever.
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	// Until the command reports that it started, the wait is bounded like any other request.
	var late atomic.Bool
	handshake := time.AfterFunc(requestTimeout, func() { late.Store(true); cancel() })
	defer handshake.Stop()
	fail := func(err error) (Result, error) {
		if late.Load() {
			return Result{}, fmt.Errorf("request handshake timed out after %s", requestTimeout)
		}
		return Result{}, err
	}

	header := http.Header{
		"Content-Type":             {"application/connect+json"},
		"Connect-Protocol-Version": {"1"},
		"Connect-Timeout-Ms":       {strconv.FormatInt(timeout.Milliseconds(), 10)},
		"Keepalive-Ping-Interval":  {keepalivePing},
	}
	if user := legacyUser(conn); user != "" {
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":")))
	}
	response, err := e.envd(ctx, conn, http.MethodPost, "/process.Process/Start", nil, bytes.NewReader(envelope(0, message)), header)
	if err != nil {
		return fail(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, maxAPIBody))
		var parsed struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &parsed)
		switch {
		case response.StatusCode == http.StatusBadGateway && parsed.Code == "":
			return Result{}, &rpcError{code: "unavailable", message: messageOf(response.StatusCode, body)}
		case parsed.Code != "":
			return Result{}, &rpcError{code: parsed.Code, message: parsed.Message}
		}
		return Result{}, &rpcError{code: codeOfStatus(response.StatusCode), message: "HTTP " + strconv.Itoa(response.StatusCode)}
	}
	if kind := strings.ToLower(response.Header.Get("Content-Type")); !strings.HasPrefix(kind, "application/connect+json") {
		return Result{}, fmt.Errorf("unsupported content type %q from the sandbox", kind)
	}

	stdout, stderr := newCapture(OutputLimit), newCapture(OutputLimit)
	reader := bufio.NewReader(response.Body)
	started := false
	for {
		flags, data, err := readEnvelope(reader, maxFrame)
		if errors.Is(err, io.EOF) {
			return Result{}, errors.New("process exited without a result")
		}
		if err != nil {
			return fail(err)
		}
		if flags&flagCompressed != 0 {
			return Result{}, errors.New("the sandbox sent a compressed message nobody asked for")
		}
		if flags&flagEndStream != 0 {
			var end struct {
				Error *struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(data, &end) != nil {
				return Result{}, &rpcError{code: "unknown", message: "invalid end stream"}
			}
			if end.Error != nil {
				return Result{}, &rpcError{code: end.Error.Code, message: end.Error.Message}
			}
			return Result{}, errors.New("process exited without a result")
		}
		var event processEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return Result{}, fmt.Errorf("the sandbox sent an event that cannot be read: %w", err)
		}
		if !started {
			if event.Event.Start == nil {
				return Result{}, errors.New("expected start event")
			}
			started = true
			handshake.Stop()
			continue
		}
		switch {
		case event.Event.Data != nil:
			for _, stream := range []struct {
				text string
				into *capture
			}{{event.Event.Data.Stdout, stdout}, {event.Event.Data.Stderr, stderr}} {
				if stream.text == "" {
					continue
				}
				chunk, err := decodeBytes(stream.text)
				if err != nil {
					return Result{}, fmt.Errorf("the sandbox sent output that is not base64: %w", err)
				}
				_, _ = stream.into.Write(chunk)
			}
		case event.Event.End != nil:
			result := Result{Stdout: stdout.String(), Stderr: stderr.String()}
			if code := event.Event.End.ExitCode; code != nil {
				result.ExitCode = *code
			} else if code := event.Event.End.ExitCodeSnake; code != nil {
				result.ExitCode = *code
			}
			return result, nil
		}
		// A keepalive, or an event this client does not know, carries nothing to act on.
	}
}

// compareVersions orders two dotted versions ("0.4.0"), ignoring a leading "v" and anything
// after the numbers. A part that is not a number counts as zero.
func compareVersions(a, b string) int {
	parse := func(version string) [3]int {
		var parts [3]int
		version = strings.TrimPrefix(strings.TrimSpace(version), "v")
		if cut := strings.IndexAny(version, "-+"); cut >= 0 {
			version = version[:cut]
		}
		for i, part := range strings.SplitN(version, ".", 3) {
			parts[i], _ = strconv.Atoi(part)
		}
		return parts
	}
	left, right := parse(a), parse(b)
	for i := range left {
		if left[i] != right[i] {
			if left[i] < right[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}
