// Package bridge is `friday bridge`: the process a cloud sandbox runs for its whole life. It waits
// for the server to write its session config, opens an ACP agent, and relays JSON-RPC frames
// between that agent and the session's Durable Object over one outbound WebSocket, until the
// server says the session is over. It is the Go port of packages/friday-cli/src/bridge.
//
// It is not the phone link in internal/phone: that one pairs a person's own computer with their
// phone through a relay that cannot read what it carries (sealed frames). The bridge runs in a
// sandbox the server made, authenticates with a per-session bearer secret over TLS, and its frames
// are plain JSON (docs/continuation/history/REMOTE.md, "Bridge ⇄ Session DO").
package bridge

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/chrisnkuno/friday-cli/internal/account/jsjson"
)

// ConfigPath is where the server writes the session config. It arrives as a file because the
// bridge is already running when the session starts: the sandbox template launches it at build
// time and the running process is snapshotted. The server writes it again after every resume with
// a fresh secret, and the bridge reconnects whenever the file's text changes.
const ConfigPath = "/etc/friday/session.json"

// ConfigFileRoot is the one place a config may ask for a file to be written: under the agent's own
// configuration folder.
const ConfigFileRoot = ".config/archymedes/"

const (
	maxFiles     = 4
	maxFileChars = 16 * 1024
)

// File is a small file to put in place before the agent starts (a provider's connection file).
type File struct{ Path, Content string }

// Config is what the bridge is told about its session.
type Config struct {
	// URL is wss://…/api/bridge/<sessionId>; ws:// only for a local address.
	URL       string
	Secret    string
	SessionID string
	// Cwd is where the agent works: the cloned repository, or an empty workspace.
	Cwd string
	// Env is added to the agent's environment, in the order the file gives it.
	Env   [][2]string
	Files []File
}

func (c Config) env(key string) (string, bool) {
	for i := len(c.Env) - 1; i >= 0; i-- {
		if c.Env[i][0] == key {
			return c.Env[i][1], true
		}
	}
	return "", false
}

var (
	localURL   = regexp.MustCompile(`^ws://(?:127\.0\.0\.1|localhost|\[::1\])(?::\d+)?/`)
	sessionID  = regexp.MustCompile(`^[A-Za-z0-9_-]{6,64}$`)
	envName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	unsafePath = regexp.MustCompile(`\.\.|//|[\x00-\x1f\\]`)
)

func jsLen(s string) int { return len(utf16.Encode([]rune(s))) }

// ParseConfig reads the config file's text; the error says what is wrong, since a bridge that
// never connects says nothing else.
func ParseConfig(raw string) (Config, error) {
	parsed, err := jsjson.Parse(raw)
	if err != nil {
		return Config{}, errors.New("session.json is not valid JSON")
	}
	object, ok := parsed.(*jsjson.Object)
	if !ok || object == nil {
		return Config{}, errors.New("session.json must be an object")
	}
	var config Config
	if config.URL, ok = object.String("url"); !ok || !(strings.HasPrefix(config.URL, "wss://") || localURL.MatchString(config.URL)) {
		return Config{}, errors.New("session.json: url must be wss:// (ws:// only for localhost)")
	}
	if config.Secret, ok = object.String("secret"); !ok || jsLen(config.Secret) < 16 {
		return Config{}, errors.New("session.json: secret is missing or too short")
	}
	if config.SessionID, ok = object.String("sessionId"); !ok || !sessionID.MatchString(config.SessionID) {
		return Config{}, errors.New("session.json: sessionId is missing or malformed")
	}
	if config.Cwd, ok = object.String("cwd"); !ok || !strings.HasPrefix(config.Cwd, "/") {
		return Config{}, errors.New("session.json: cwd must be an absolute path")
	}
	if env, present := object.Get("env"); present {
		values, ok := env.(*jsjson.Object)
		if !ok || values == nil {
			return Config{}, errors.New("session.json: env must be an object")
		}
		for _, key := range values.Keys() {
			value, isString := values.String(key)
			if !envName.MatchString(key) || !isString {
				return Config{}, fmt.Errorf("session.json: env.%s must be a string under a plain name", key)
			}
			config.Env = append(config.Env, [2]string{key, value})
		}
	}
	if files, present := object.Get("files"); present {
		list, ok := files.([]any)
		if !ok || len(list) > maxFiles {
			return Config{}, fmt.Errorf("session.json: files must be a list of at most %d", maxFiles)
		}
		for _, item := range list {
			entry, _ := item.(*jsjson.Object)
			path, hasPath := entry.String("path")
			content, hasContent := entry.String("content")
			if !hasPath || !hasContent {
				return Config{}, errors.New("session.json: each file needs a path and content, as text")
			}
			if !strings.HasPrefix(path, ConfigFileRoot) || jsLen(path) > 200 || unsafePath.MatchString(path) || strings.HasSuffix(path, "/") {
				return Config{}, fmt.Errorf("session.json: a file may only go under %s", ConfigFileRoot)
			}
			if jsLen(content) > maxFileChars {
				return Config{}, errors.New("session.json: a file is too large")
			}
			config.Files = append(config.Files, File{Path: path, Content: content})
		}
	}
	return config, nil
}
