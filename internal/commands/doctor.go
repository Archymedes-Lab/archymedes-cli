package commands

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chrisnkuno/friday-cli/internal/core/llm"
	"github.com/chrisnkuno/friday-cli/internal/core/settings"
	"github.com/chrisnkuno/friday-cli/internal/core/update"
)

// `friday doctor` probes everything Friday reaches over the network, each on its own, and says
// which one is failing (platform/doctor.ts). The usual report is "Friday says there is no
// internet, but the internet works": the model API is reachable and the exchange-rate host is
// not, or the other way round. A provider's probe is its model list, asked with the saved key, so
// a wrong key is found here (401) and not one turn into a session. The settings file is checked
// too: a settings.json that cannot be read is why a saved key "does nothing".

// defaultFXEndpoints are the exchange-rate hosts (platform/endpoints.ts: FX_ENDPOINTS).
var defaultFXEndpoints = []string{
	"https://cdn.jsdelivr.net/npm/@fawazahmed0/currency-api@latest/v1/currencies",
	"https://latest.currency-api.pages.dev/v1/currencies",
}

// probeTimeout bounds one probe; they run together, so it bounds the whole command.
const probeTimeout = 5 * time.Second

// diagnosis is what went wrong with a request, by kind, in words (platform/network.ts).
type diagnosis struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

// check is one thing doctor looks at, and after the run, what it found.
type check struct {
	ID string
	// Purpose is what it is for, e.g. "model API · Anthropic".
	Purpose string
	// URL is what is asked; for the settings file, its path. Neither is ever printed in a report.
	URL     string
	Headers map[string]string
	// Required is false when Friday runs without it (rates, the update check, Ollama, a provider
	// with no key).
	Required bool
	// Configured is false for a provider with no credentials: nothing to reach, so it is skipped.
	Configured bool
	// Local is a check of this computer (the settings file), not a request.
	Local bool

	OK        bool
	Skipped   bool
	Ms        int64
	Status    int
	RequestID string
	Diagnosis *diagnosis
}

// hostOf is the host of a URL, for messages that name what failed; anything else comes back whole.
func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

func (k check) host() string {
	if k.Local {
		return settings.FileName
	}
	return hostOf(k.URL)
}

// doctorChecks lists what will be looked at: the settings file, one model API per provider, the
// exchange-rate hosts and the update registry, in that order.
func (c *command) doctorChecks() []check {
	checks := []check{{ID: "config:settings", Purpose: "settings file", URL: settings.File(c.env.ConfigDir), Required: true, Configured: true, Local: true}}
	for _, p := range llm.Providers {
		configured := len(llm.Requirements(p, c.vars)) == 0
		k := check{
			ID: "provider:" + p.ID, Purpose: "model API " + c.glyph.middot + " " + p.Label,
			// Ollama needs no key, so it is always configured; a local daemon nobody started is
			// not a failure, so it is never required.
			Required: configured && p.ID != "ollama", Configured: configured,
		}
		base := strings.TrimSpace(c.vars.Get(p.Prefix() + "_BASE_URL"))
		if base == "" {
			base = p.BaseURL
		}
		switch endpoint, ok := llm.ModelsEndpoint(p.ID, c.vars); {
		case ok:
			k.URL, k.Headers = endpoint.URL, endpoint.Headers
		case p.ID == "archymedes-cloud" && base != "":
			k.URL = strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1") + "/healthz"
		default:
			k.URL = base
		}
		checks = append(checks, k)
	}
	fx := c.env.FXEndpoints
	if fx == nil {
		fx = defaultFXEndpoints
	}
	for i, base := range fx {
		// The same document the lookup asks for: both hosts answer 404 for the folder itself.
		checks = append(checks, check{ID: fmt.Sprintf("fx:%d", i), Purpose: "FX rate lookup (optional)", URL: strings.TrimRight(base, "/") + "/usd.json", Configured: true})
	}
	registry := update.DefaultRegistry
	for _, key := range []string{"ARCHYMEDES_UPDATE_REGISTRY", "npm_config_registry"} {
		if v := c.vars.Get(key); v != "" {
			registry = strings.TrimRight(v, "/")
			break
		}
	}
	return append(checks, check{ID: "update", Purpose: "self-update check (optional)", URL: registry, Configured: true})
}

// probeClient is the caller's client, except that it never follows a redirect to another host: a
// probe carries a key in its headers, and a key must not be walked to wherever a redirect points.
func probeClient(base *http.Client) *http.Client {
	client := *base
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || req.URL.Host != via[0].URL.Host {
			return http.ErrUseLastResponse
		}
		return nil
	}
	return &client
}

func (c *command) probe(ctx context.Context, client *http.Client, k check) check {
	if !k.Configured {
		k.Skipped = true
		return k
	}
	if k.Local {
		return checkSettingsFile(k)
	}
	started := c.env.Now()
	elapsed := func() int64 { return max(0, c.env.Now().Sub(started).Milliseconds()) }
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.URL, nil)
	if err != nil {
		k.Ms = elapsed()
		k.Diagnosis = &diagnosis{Kind: "bad_request", Message: fmt.Sprintf("%s is not a URL Friday can ask: %v", k.Purpose, err), Hint: "Check the base-URL setting."}
		return k
	}
	req.Header.Set("User-Agent", llm.UserAgent)
	for name, value := range k.Headers {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	k.Ms = elapsed()
	if err != nil {
		d := classifyNetworkError(err, 0, k.host(), k.Purpose)
		k.Diagnosis = &d
		return k
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	k.Status = resp.StatusCode
	for _, header := range []string{"x-request-id", "request-id", "cf-ray"} {
		if id := resp.Header.Get(header); id != "" {
			k.RequestID = id
			break
		}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		k.OK = true
		return k
	}
	d := classifyNetworkError(fmt.Errorf("%s", resp.Status), resp.StatusCode, k.host(), k.Purpose)
	k.Diagnosis = &d
	return k
}

// checkSettingsFile passes when settings.json is absent (nothing saved yet) or is a JSON object.
func checkSettingsFile(k check) check {
	data, err := os.ReadFile(k.URL)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		k.OK = true
	case err != nil:
		k.Diagnosis = &diagnosis{Kind: "config", Message: "The settings file cannot be read: " + err.Error(), Hint: "Fix its permissions, or remove it and run `friday settings`."}
	default:
		var object map[string]any
		if jsonErr := json.Unmarshal(data, &object); jsonErr != nil {
			k.Diagnosis = &diagnosis{Kind: "config", Message: "The settings file is not valid JSON, so nothing saved in it is used: " + jsonErr.Error(), Hint: "Fix it by hand, or remove it and run `friday settings`."}
		} else {
			k.OK = true
		}
	}
	return k
}

// runChecks runs every check at once; the whole command takes at most one probe's timeout.
func (c *command) runChecks(ctx context.Context) []check {
	checks := c.doctorChecks()
	client := probeClient(c.env.HTTP)
	var wg sync.WaitGroup
	for i := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			checks[i] = c.probe(ctx, client, checks[i])
		}()
	}
	wg.Wait()
	return checks
}

// doctorExitCode is 1 when something Friday needs is wrong — a configured provider's API cannot
// be used, or the settings file cannot be read — and 0 otherwise. An optional host that is down,
// or a provider with no key, does not fail the check.
func doctorExitCode(checks []check) int {
	for _, k := range checks {
		if k.Required && !k.OK && !k.Skipped {
			return ExitFailed
		}
	}
	return ExitOK
}

func (c *command) runDoctor(ctx context.Context) int {
	checks := c.runChecks(ctx)
	if c.inv.report {
		data, _ := json.MarshalIndent(c.doctorReport(checks), "", "  ")
		c.outf("%s\n", data)
	} else {
		c.outf("%s\n", c.renderDoctor(checks))
	}
	return doctorExitCode(checks)
}

func (c *command) renderDoctor(checks []check) string {
	width := 0
	for _, k := range checks {
		width = max(width, len([]rune(k.host())))
	}
	lines := []string{"Friday connectivity check", ""}
	var failed, optional, problems []string
	required := 0
	for _, k := range checks {
		mark, colour, detail := c.glyph.cross, ansiRed, ""
		kind := "unreachable"
		if k.Diagnosis != nil {
			kind = k.Diagnosis.Kind
		}
		status := ""
		if k.Status != 0 {
			status = fmt.Sprintf(" %s HTTP %d", c.glyph.middot, k.Status)
		}
		switch {
		case !k.Configured:
			mark, colour, detail = c.glyph.empty, ansiDim, "not configured — set an API key to use this provider"
		case k.OK && k.Local:
			mark, colour, detail = c.glyph.check, ansiGreen, "readable"
		case k.OK:
			mark, colour, detail = c.glyph.check, ansiGreen, fmt.Sprintf("%dms%s", k.Ms, status)
		case kind == "timeout":
			detail = fmt.Sprintf("timed out after %ds", (k.Ms+500)/1000)
		default:
			detail = kind + status
		}
		lines = append(lines, fmt.Sprintf("  %s %s  %s %s", c.paint(colour, mark), c.paint(colour, padRight(k.host(), width)), padRight(k.Purpose, 30), detail))
		if strings.HasPrefix(k.ID, "provider:") && k.Required {
			required++
		}
		switch {
		case k.OK || !k.Configured:
		case k.Required:
			failed = append(failed, k.host())
			if k.Diagnosis != nil {
				problems = append(problems, k.Diagnosis.Message)
				if k.Diagnosis.Hint != "" {
					problems = append(problems, "  "+k.Diagnosis.Hint)
				}
			}
		default:
			optional = append(optional, fmt.Sprintf("%s (%s)", k.host(), kind))
		}
	}
	lines = append(lines, "")
	switch {
	case len(failed) > 0:
		lines = append(lines, c.paint(ansiRed, "  Friday cannot use: "+strings.Join(failed, ", ")+"."))
		for _, problem := range problems {
			lines = append(lines, c.paint(ansiDim, "  "+problem))
		}
		lines = append(lines, c.paint(ansiDim, "  Fix the connection, the key or the base URL (<PROVIDER>_BASE_URL) in friday settings, then retry."))
	case required == 0:
		lines = append(lines, c.paint(ansiYellow, "  No provider is configured — set an API key to use Friday."))
	default:
		lines = append(lines, c.paint(ansiGreen, "  All required endpoints are reachable."))
	}
	if len(optional) > 0 {
		lines = append(lines, c.paint(ansiDim, "  Optional: "+strings.Join(optional, ", ")+" — Friday still runs; FX costs may fall back to the provider currency."))
	}
	return strings.Join(append(lines, ""), "\n")
}

// doctorReport is a support artifact safe to paste into an issue. It is an allowlist: hosts and
// request ids are operational identifiers; URLs, headers, environment values, file paths and
// response bodies are never in it. Serialising the environment and redacting afterwards is how
// secrets leak, so nothing here is built that way.
func (c *command) doctorReport(checks []check) map[string]any {
	cli := map[string]any{"version": c.env.Version, "platform": c.env.GOOS, "arch": c.env.GOARCH, "runtime": "Go " + strings.TrimPrefix(runtime.Version(), "go")}
	if provider, ok := llm.Lookup(c.vars.Get("ARCHYMEDES_PROVIDER")); ok {
		cli["provider"] = provider.ID
		if model := c.vars.Get(provider.Prefix() + "_MODEL"); model != "" {
			cli["model"] = model
		}
	}
	endpoints := make([]map[string]any, 0, len(checks))
	for _, k := range checks {
		entry := map[string]any{"id": k.ID, "purpose": k.Purpose, "host": k.host(), "configured": k.Configured, "required": k.Required, "ok": k.OK}
		if k.Skipped {
			entry["skipped"] = true
		}
		if !k.Skipped && !k.Local {
			entry["ms"] = k.Ms
		}
		if k.Status != 0 {
			entry["status"] = k.Status
		}
		if k.RequestID != "" {
			entry["requestId"] = k.RequestID
		}
		if k.Diagnosis != nil {
			entry["diagnosis"] = k.Diagnosis
		}
		endpoints = append(endpoints, entry)
	}
	return map[string]any{
		"schema":      "archymedes-doctor-report/v1",
		"generatedAt": c.env.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"cli":         cli,
		"terminal":    map[string]any{"columns": c.env.Width, "tty": c.env.Terminal},
		"history":     map[string]any{"mode": "portable"},
		"endpoints":   endpoints,
	}
}

// classifyNetworkError says what kind of failure a request met, in words that name the host
// (classifyNetworkError in platform/network.ts, for the failures one GET can have). status is the
// HTTP status when the host answered, 0 when it did not.
func classifyNetworkError(err error, status int, host, purpose string) diagnosis {
	if host == "" {
		host = "the server"
	}
	subject := "The request to " + host
	if purpose != "" {
		subject = purpose + " to " + host
	}
	doctorHint := "run `friday doctor` to test each endpoint."
	switch {
	case status == 404:
		return diagnosis{"not_found", subject + " returned 404 Not Found — the host is reachable, but the API route does not exist.",
			"For an OpenAI-compatible provider use a base URL ending in /v1."}
	case status == 401:
		return diagnosis{"authentication", subject + " rejected the configured credentials (401 Unauthorized).",
			"Run `friday settings` and replace the provider API key, then run `friday doctor` again."}
	case status == 403:
		return diagnosis{"permission", subject + " denied this account (403 Forbidden).", "Confirm the account and key may use this provider."}
	case status == 429:
		return diagnosis{"rate_limit", subject + " is rate-limited.", "Wait briefly and retry."}
	case status == 400 || status == 422:
		return diagnosis{"bad_request", subject + " rejected the request as invalid.", "Check the provider's base URL in `friday settings`."}
	case status == 408:
		return diagnosis{"timeout", subject + " timed out — " + host + " is slow, or the network is blocking it.", "Retry, or " + doctorHint}
	case status == 409 || status == 425 || (status >= 500 && status < 600):
		return diagnosis{"server_error", fmt.Sprintf("%s is unavailable because the provider returned a server error (HTTP %d).", subject, status),
			"Wait briefly and check the provider's status page."}
	case status != 0:
		return diagnosis{Kind: "aborted", Message: fmt.Sprintf("%s answered HTTP %d.", subject, status)}
	}
	message := ""
	if err != nil {
		message = err.Error()
	}
	var (
		dnsErr   *net.DNSError
		certErr  *tls.CertificateVerificationError
		hostErr  x509.HostnameError
		authErr  x509.UnknownAuthorityError
		invalid  x509.CertificateInvalidError
		recErr   tls.RecordHeaderError
		netErr   net.Error
		timedOut = errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded)
	)
	if !timedOut && errors.As(err, &netErr) {
		timedOut = netErr.Timeout()
	}
	switch {
	case errors.As(err, &dnsErr):
		return diagnosis{"dns", subject + " could not be resolved — DNS failed for " + host + ", so the address may be wrong or the network's resolver is blocking it.",
			"Check the base-URL setting, or " + doctorHint}
	case errors.As(err, &certErr) || errors.As(err, &hostErr) || errors.As(err, &authErr) || errors.As(err, &invalid) || errors.As(err, &recErr) ||
		strings.Contains(message, "x509:") || strings.Contains(message, "tls:"):
		return diagnosis{"tls", "The TLS certificate for " + host + " could not be verified — a proxy is intercepting the connection, or the certificate is invalid.",
			"If a corporate proxy is intercepting traffic this is expected; otherwise the certificate may be misconfigured."}
	case timedOut:
		return diagnosis{"timeout", subject + " timed out — " + host + " is slow, or the network is blocking it.", "Retry, or " + doctorHint}
	case errors.Is(err, syscall.ECONNREFUSED):
		return diagnosis{"refused", subject + " was refused — nothing is listening at " + host + ", or a firewall/proxy blocked it.",
			"A firewall, proxy, or the host itself is refusing the connection."}
	case errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		return diagnosis{"reset", "The connection to " + host + " was reset mid-request — a proxy, firewall, or the server dropped it.",
			"A proxy or firewall may be dropping the connection. Retry."}
	case errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETDOWN) || errors.Is(err, syscall.EADDRNOTAVAIL):
		return diagnosis{"unreachable", "No network route to " + host + " — the destination is unreachable from this network.",
			"The network cannot reach this destination — check the connection or a blocking firewall."}
	case errors.Is(err, context.Canceled):
		return diagnosis{Kind: "aborted", Message: subject + " was aborted before completing — it was cancelled."}
	}
	return diagnosis{"reset", "The connection to " + host + " failed — " + message, "A proxy or firewall may be dropping the connection. Retry."}
}
