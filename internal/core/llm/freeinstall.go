package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The anonymous install token for a free gateway (free-install.ts; `POST /v1/install` in
// packages/free-gateway).
//
// A token only says "this installation", with a random id, so the gateway can apply per-install
// limits instead of the tighter per-address ones. It is optional: every failure here (no network,
// a 429 issuance limit, a 503 from a gateway with tokens off, a corrupt file) means "send no
// token", never an error, and getting one never holds a request up for longer than the timeout.
// It is kept in free-install.json in the config directory, the file the TypeScript engine reads
// and writes, so both engines are one installation to the gateway.

const (
	freeInstallHeader       = "x-archymedes-install"
	freeInstallStatusHeader = "x-archymedes-install-status"
	// freeInstallTimeout is the longest a request waits for a token before going without one.
	freeInstallTimeout = 5 * time.Second
	// installRetryAfterFailure is how long a failed issuance waits, unless the gateway names a time.
	installRetryAfterFailure = 10 * time.Minute
	installMaxRetryAfter     = 24 * time.Hour
)

// storedInstall is free-install.json.
type storedInstall struct {
	Gateway   string `json:"gateway"`
	Token     string `json:"token"`
	InstallID string `json:"install_id,omitempty"`
	IssuedAt  string `json:"issued_at,omitempty"`
}

// FreeInstallFile is where the install token is kept.
func FreeInstallFile(configDir string) string { return filepath.Join(configDir, "free-install.json") }

var headerSafe = regexp.MustCompile(`^[\x21-\x7e]+$`)

// installTokenOf is a header-safe, bounded token; anything else from the gateway or the file is "".
func installTokenOf(v any) string {
	if s, ok := v.(string); ok && len(s) <= 4096 && headerSafe.MatchString(s) {
		return s
	}
	return ""
}

func installLabel(v any) string {
	if s, ok := v.(string); ok && len(s) <= 128 {
		return s
	}
	return ""
}

// installFields reads a token record, from the file or from the gateway's answer.
func installFields(data []byte) storedInstall {
	var raw map[string]any
	if json.Unmarshal(data, &raw) != nil {
		return storedInstall{}
	}
	return storedInstall{
		Gateway: installLabel(raw["gateway"]), Token: installTokenOf(raw["token"]),
		InstallID: installLabel(raw["install_id"]), IssuedAt: installLabel(raw["issued_at"]),
	}
}

// freeInstall is one gateway's install token: read from the file, else issued once and saved.
type freeInstall struct {
	gateway string
	file    string
	client  *http.Client
	timeout time.Duration
	now     func() time.Time

	mu       sync.Mutex
	token    string
	loaded   bool
	pending  chan struct{} // closed when the load in flight ends
	retryAt  time.Time
	reissued bool
	disabled bool
}

// current is the token to send now, without waiting or issuing.
func (f *freeInstall) current() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.disabled {
		return ""
	}
	return f.token
}

// get is the token, issuing one if needed. Concurrent callers share one issuance, and none waits
// longer than the timeout or its own context.
func (f *freeInstall) get(ctx context.Context) string {
	f.mu.Lock()
	if f.disabled || f.token != "" {
		f.mu.Unlock()
		return f.current()
	}
	if f.pending == nil {
		f.pending = make(chan struct{})
		go f.load(f.pending)
	}
	pending := f.pending
	f.mu.Unlock()
	timer := time.NewTimer(f.timeout)
	defer timer.Stop()
	select {
	case <-pending:
	case <-timer.C:
	case <-ctx.Done():
	}
	return f.current()
}

// observe is fed the status header of a response to a request that carried sent. A token the
// gateway calls invalid is dropped and replaced on the next request, once per process; a second
// rejection stops sending tokens for the rest of it.
func (f *freeInstall) observe(status, sent string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sent == "" || !strings.EqualFold(strings.TrimSpace(status), "invalid") || sent != f.token {
		return
	}
	f.token = ""
	_ = os.Remove(f.file)
	if f.reissued {
		f.disabled = true
		return
	}
	f.reissued, f.retryAt = true, time.Time{}
}

func (f *freeInstall) load(done chan struct{}) {
	defer func() {
		f.mu.Lock()
		f.pending = nil
		f.mu.Unlock()
		close(done)
	}()
	f.mu.Lock()
	first := !f.loaded
	f.loaded = true
	wait := f.now().Before(f.retryAt)
	f.mu.Unlock()
	if first {
		data, _ := os.ReadFile(f.file)
		// A token from another deployment would only be rejected there.
		if stored := installFields(data); stored.Token != "" && stored.Gateway == f.gateway {
			f.mu.Lock()
			f.token = stored.Token
			f.mu.Unlock()
			return
		}
	}
	if wait {
		return
	}
	issued, retryAfter := f.issue()
	f.mu.Lock()
	defer f.mu.Unlock()
	if issued.Token == "" {
		f.retryAt = f.now().Add(retryAfter)
		return
	}
	f.token = issued.Token
	_ = writeStateFile(f.file, issued)
}

// issue asks the gateway for a token. Without one it says how long to wait before asking again.
func (f *freeInstall) issue() (storedInstall, time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), f.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.gateway+"/v1/install", nil)
	if err != nil {
		return storedInstall{}, installRetryAfterFailure
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("user-agent", UserAgent)
	resp, err := f.client.Do(req)
	if err != nil {
		return storedInstall{}, installRetryAfterFailure
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return storedInstall{}, installRetryAfter(resp.Header, f.now())
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	issued := installFields(body)
	issued.Gateway = f.gateway
	return issued, installRetryAfterFailure
}

// installRetryAfter is when a refused issuance may be tried again: the gateway's retry-after, else
// its reset time, else the default, never more than a day.
func installRetryAfter(h http.Header, now time.Time) time.Duration {
	if seconds, err := strconv.ParseFloat(strings.TrimSpace(h.Get("retry-after")), 64); err == nil && seconds > 0 {
		return time.Duration(min(seconds, installMaxRetryAfter.Seconds()) * float64(time.Second))
	}
	if reset, ok := isoTime(h.Get(freeResetHeader)); ok && reset.After(now) {
		return min(reset.Sub(now), installMaxRetryAfter)
	}
	return installRetryAfterFailure
}
