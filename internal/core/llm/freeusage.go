package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Free mode's token meter (free-usage.ts): how much of today's allowance this machine has spent,
// and what the gateway says is left.
//
// Two independent numbers. A local count per UTC day, in free-usage.json in the config directory
// (the file the TypeScript engine writes, so both engines add to one total), which survives
// restarts. And the gateway's own figure from its allowance headers, which describe the allowance
// at the start of the request, so the request's own measured total is taken off to say what is
// left after it. Neither may fail a model call: a meter that cannot write under-counts, it does
// not stop the work it is counting.

const (
	freeRemainingTokensHeader   = "x-free-remaining-tokens"
	freeRemainingRequestsHeader = "x-free-remaining-requests"
	freeResetHeader             = "x-free-reset-utc"
	freeWarningHeader           = "x-free-allowance-warning"
	// freeKeptDays is how many days the file holds; older ones go on the next write.
	freeKeptDays   = 7
	maxSafeInteger = 1<<53 - 1
)

// FreeStateDir is the config directory free mode keeps its files in (archymedesConfigDirectory in
// cli/memory.ts): ARCHYMEDES_CONFIG_DIR, else the platform's own place.
func FreeStateDir(env Env) string {
	if dir := env.Get("ARCHYMEDES_CONFIG_DIR"); dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			return abs
		}
		return dir
	}
	home := env.Get("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(firstNonEmpty(env.Get("APPDATA"), filepath.Join(firstNonEmpty(env.Get("USERPROFILE"), home), "AppData", "Roaming")), "Archymedes")
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Archymedes")
	}
	return filepath.Join(firstNonEmpty(env.Get("XDG_CONFIG_HOME"), filepath.Join(home, ".config")), "archymedes")
}

// writeStateFile replaces a JSON file in one step, readable only by its owner, in the layout the
// TypeScript engine writes (two-space indent, a final newline).
func writeStateFile(file string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), filepath.Base(file)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(data, '\n'))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o600)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), file)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// isoTime reads an ISO-8601 timestamp of a sensible length.
func isoTime(text string) (time.Time, bool) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 64 {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	return t, err == nil
}

// isoText is a time as JavaScript's toISOString writes it, so both engines show one spelling.
func isoText(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// utcDay is the UTC calendar day, the key the gateway's allowance resets on.
func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

// freeAllowanceHeaders are the allowance facts one gateway response carried, before the request's
// own usage is taken off.
type freeAllowanceHeaders struct {
	remainingTokens, remainingRequests *int64
	resetsAt                           string
	warning                            string
}

var (
	tokenCount   = regexp.MustCompile(`^\d{1,12}$`)
	requestCount = regexp.MustCompile(`^\d{1,9}$`)
)

// parseFreeAllowance reads the allowance headers, or reports that the response carried none.
// Every field is checked on its own: a malformed count is dropped rather than read as zero (which
// would announce an exhausted day that is not), and the warning is bounded and stripped of control
// characters, because it is shown as it is.
func parseFreeAllowance(h http.Header) (freeAllowanceHeaders, bool) {
	var out freeAllowanceHeaders
	count := func(name string, shape *regexp.Regexp) *int64 {
		text := strings.TrimSpace(h.Get(name))
		if !shape.MatchString(text) {
			return nil
		}
		n, _ := strconv.ParseInt(text, 10, 64)
		return &n
	}
	out.remainingTokens = count(freeRemainingTokensHeader, tokenCount)
	out.remainingRequests = count(freeRemainingRequestsHeader, requestCount)
	if at, ok := isoTime(h.Get(freeResetHeader)); ok {
		out.resetsAt = isoText(at)
	}
	out.warning = clip(controlChars.ReplaceAllString(strings.TrimSpace(h.Get(freeWarningHeader)), ""), 200)
	return out, out.remainingTokens != nil || out.remainingRequests != nil || out.resetsAt != "" || out.warning != ""
}

// clip is text cut to at most n characters.
func clip(text string, n int) string {
	if r := []rune(text); len(r) > n {
		return string(r[:n])
	}
	return text
}

// FreeAllowance is where the day's free allowance stands after a call (ModelAllowance in
// agent-runtime.ts). The remaining figures and the reset come from the gateway and are absent
// until it has said them.
type FreeAllowance struct {
	// Date is the UTC day UsedTokens was counted on.
	Date              string `json:"date"`
	UsedTokens        int64  `json:"usedTokens"`
	RemainingTokens   *int64 `json:"remainingTokens,omitempty"`
	RemainingRequests *int64 `json:"remainingRequests,omitempty"`
	ResetsAt          string `json:"resetsAt,omitempty"`
	Warning           string `json:"warning,omitempty"`
}

// allowanceAfterCall is the day after a call that spent spent tokens. The gateway's figures are
// from before the request, so the call comes off them; floored at zero, because the gateway lets
// the request that crosses the line finish.
func allowanceAfterCall(date string, used int64, gateway freeAllowanceHeaders, spent int64) FreeAllowance {
	out := FreeAllowance{Date: date, UsedTokens: used, ResetsAt: gateway.resetsAt, Warning: gateway.warning}
	if gateway.remainingTokens != nil {
		left := max(0, *gateway.remainingTokens-max(0, spent))
		out.RemainingTokens = &left
	}
	if gateway.remainingRequests != nil {
		left := max(0, *gateway.remainingRequests-1)
		out.RemainingRequests = &left
	}
	return out
}

// compactTokens is a token count short enough for a status line: 950, 12.3k, 1.2M.
func compactTokens(tokens int64) string {
	value := max(0, tokens)
	unit, suffix := int64(1_000), "k"
	switch {
	case value < 1_000:
		return strconv.FormatInt(value, 10)
	case value >= 999_950:
		unit, suffix = 1_000_000, "M"
	}
	tenths := (value*10 + unit/2) / unit // rounded half up, as toFixed does
	if tenths%10 == 0 {
		return fmt.Sprintf("%d%s", tenths/10, suffix)
	}
	return fmt.Sprintf("%d.%d%s", tenths/10, tenths%10, suffix)
}

// resetClock is `00:00 UTC` for an ISO timestamp, "" when it is not one.
func resetClock(resetsAt string) string {
	at, ok := isoTime(resetsAt)
	if !ok {
		return ""
	}
	return at.UTC().Format("15:04") + " UTC"
}

// FormatFreeAllowance is the one-line meter: `today 12.3k tok · 87.7k left · 287 req left ·
// resets 00:00 UTC`. A count from an earlier day reads as zero: a snapshot taken before midnight
// UTC must not be shown as this morning's spend.
func FormatFreeAllowance(a FreeAllowance, now time.Time) string {
	used := a.UsedTokens
	if a.Date != utcDay(now) {
		used = 0
	}
	parts := []string{"today " + compactTokens(used) + " tok"}
	if a.RemainingTokens != nil {
		parts = append(parts, compactTokens(*a.RemainingTokens)+" left")
	}
	if a.RemainingRequests != nil {
		parts = append(parts, fmt.Sprintf("%d req left", *a.RemainingRequests))
	}
	if reset := resetClock(a.ResetsAt); reset != "" {
		parts = append(parts, "resets "+reset)
	}
	return strings.Join(parts, " · ")
}

var usageDay = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// parseFreeUsageDays keeps only well-formed `YYYY-MM-DD` keys with whole, non-negative totals.
func parseFreeUsageDays(data []byte) map[string]int64 {
	var file struct {
		Days map[string]any `json:"days"`
	}
	days := map[string]int64{}
	if json.Unmarshal(data, &file) != nil {
		return days
	}
	for date, total := range file.Days {
		n, ok := total.(float64)
		if usageDay.MatchString(date) && ok && n >= 0 && n <= maxSafeInteger && n == float64(int64(n)) {
			days[date] = int64(n)
		}
	}
	return days
}

// pruneFreeUsageDays keeps the newest week: the file never grows past seven numbers.
func pruneFreeUsageDays(days map[string]int64) map[string]int64 {
	dates := make([]string, 0, len(days))
	for date := range days {
		dates = append(dates, date)
	}
	slices.Sort(dates)
	kept := map[string]int64{}
	for _, date := range dates[max(0, len(dates)-freeKeptDays):] {
		kept[date] = days[date]
	}
	return kept
}

// FreeUsageFile is where the day's count is kept.
func FreeUsageFile(configDir string) string { return filepath.Join(configDir, "free-usage.json") }

// freeUsageMeter adds every free call to today's total. Writes are in turn within the process and
// read the file again each time, so two processes on one machine add to each other's count rather
// than overwrite it, except in the rare overlapping write, which under-counts by one call.
type freeUsageMeter struct {
	file string
	now  func() time.Time
	mu   sync.Mutex
}

// record adds tokens to today's total and returns it. A failed write still returns the sum.
func (m *freeUsageMeter) record(tokens int64) (date string, used int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	date = utcDay(m.now())
	data, _ := os.ReadFile(m.file)
	days := parseFreeUsageDays(data)
	days[date] += max(0, tokens)
	_ = writeStateFile(m.file, map[string]any{"version": 1, "days": pruneFreeUsageDays(days)})
	return date, days[date]
}
