// Package client talks to the teamx server: configuration and JSON over HTTP.
// It imports only the standard library so hooks start fast.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/enyonee/teamx/internal/api"
)

// Version is this client's build version; main sets it. Every request names it in the
// VersionHeader, so the server can tell an outdated client to update.
var Version = "dev"

// VersionHeader carries the client's version on every request (clients before v0.3.1 send none).
const VersionHeader = "X-Teamx-Version"

// DefaultURL is used when neither TEAMX_URL nor the config file names a server.
const DefaultURL = "http://127.0.0.1:8765"

// Config is the client configuration file (~/.config/teamx/config.json).
type Config struct {
	URL string `json:"url"`
	// PrivateRepos: normalised repositories (glob, `*` matches any text) whose sessions are
	// private: they read the team's context but publish nothing. PrivatePaths: directories
	// (`~` allowed; everything below counts, `=dir` only the directory itself) with the same effect.
	PrivateRepos []string `json:"private_repos,omitempty"`
	PrivatePaths []string `json:"private_paths,omitempty"`
	// Quiet turns quiet mode on for every session (as TEAMX_QUIET=1 does): agents get no hint
	// to follow the inbox, are not woken by teammates' questions and do not answer them on their
	// own; the questions wait in the inbox and show in the teamx block.
	Quiet bool `json:"quiet,omitempty"`
	// Notify false turns off desktop notifications of new questions and answers (as
	// TEAMX_NOTIFY=0 does); unset means on.
	Notify *bool `json:"notify,omitempty"`
	// Private makes every session private (as TEAMX_PRIVATE=1 does); `teamx private on --global`.
	Private bool `json:"private,omitempty"`
	// UserName and UserEmail are who you are to the team: they override git's user.name and
	// user.email (TEAMX_USER_NAME / TEAMX_USER_EMAIL override them); `teamx whoami --set-...`.
	UserName  string `json:"user_name,omitempty"`
	UserEmail string `json:"user_email,omitempty"`
	// AutoUpdate false turns off the automatic update of the binary (as TEAMX_AUTOUPDATE=0
	// does); unset means on.
	AutoUpdate *bool `json:"autoupdate,omitempty"`
}

// NotifyOn reports whether desktop notifications are on: TEAMX_NOTIFY=0/off/false/no or
// "notify": false in the config turn them off.
func NotifyOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TEAMX_NOTIFY"))) {
	case "0", "off", "false", "no":
		return false
	case "1", "on", "true", "yes":
		return true
	}
	n := LoadConfig().Notify
	return n == nil || *n
}

// ConfigPath is TEAMX_CONFIG, else $XDG_CONFIG_HOME/teamx/config.json, else
// ~/.config/teamx/config.json (on Windows %APPDATA%\teamx\config.json).
func ConfigPath() string {
	if p := os.Getenv("TEAMX_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(BaseDir("XDG_CONFIG_HOME", ".config", "APPDATA", "Roaming"), "teamx", "config.json")
}

// BaseDir is the per-user base directory: the XDG variable xdg when set, else on Windows the
// variable win (APPDATA, LOCALAPPDATA) or <home>\AppData\<winDir>, else <home>/<unixDir>.
func BaseDir(xdg, unixDir, win, winDir string) string {
	if d := os.Getenv(xdg); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" {
		if d := os.Getenv(win); d != "" {
			return d
		}
		return filepath.Join(home, "AppData", winDir)
	}
	return filepath.Join(home, unixDir)
}

// LoadConfig reads the config file; TEAMX_URL overrides the URL.
func LoadConfig() Config {
	var c Config
	if b, err := os.ReadFile(ConfigPath()); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if u := os.Getenv("TEAMX_URL"); u != "" {
		c.URL = u
	}
	if c.URL == "" {
		c.URL = DefaultURL
	}
	c.URL = strings.TrimRight(c.URL, "/")
	return c
}

// SaveConfig writes the config file with mode 0600 and returns its path.
func SaveConfig(c Config) (string, error) {
	p := ConfigPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	c.URL = strings.TrimRight(c.URL, "/")
	// keep the private lists of an existing config: install saves only the URL
	if old, err := os.ReadFile(p); err == nil {
		var prev Config
		if json.Unmarshal(old, &prev) == nil {
			if c.PrivateRepos == nil {
				c.PrivateRepos = prev.PrivateRepos
			}
			if c.PrivatePaths == nil {
				c.PrivatePaths = prev.PrivatePaths
			}
			c.Quiet = c.Quiet || prev.Quiet // SetQuietConfig is the one way to turn it off
			if c.Notify == nil {
				c.Notify = prev.Notify
			}
			c.Private = c.Private || prev.Private // SetConfigKey is the one way to turn it off
			if c.UserName == "" {
				c.UserName = prev.UserName
			}
			if c.UserEmail == "" {
				c.UserEmail = prev.UserEmail
			}
			if c.AutoUpdate == nil {
				c.AutoUpdate = prev.AutoUpdate
			}
		}
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return p, os.WriteFile(p, append(b, '\n'), 0o600)
}

// SetQuietConfig turns the global quiet mode of the config file on or off, keeping every other
// key of the file as it is, and returns the file's path.
func SetQuietConfig(on bool) (string, error) {
	if on {
		return SetConfigKey("quiet", true)
	}
	return SetConfigKey("quiet", nil)
}

// SetConfigKey sets one key of the config file (nil or "" removes it), keeping every other
// key as it is, and returns the file's path.
func SetConfigKey(key string, value any) (string, error) {
	p := ConfigPath()
	doc := map[string]any{}
	if b, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(b, &doc); err != nil {
			return p, fmt.Errorf("%s: %w", p, err)
		}
	}
	if value == nil || value == "" {
		delete(doc, key)
	} else {
		doc[key] = value
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return p, err
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	return p, os.WriteFile(p, append(b, '\n'), 0o600)
}

// Client calls the server.
type Client struct {
	URL  string
	HTTP *http.Client
}

// New returns a client for the configured server.
func New() *Client {
	return &Client{URL: LoadConfig().URL, HTTP: &http.Client{}}
}

// HTTPError is a non-2xx answer from the server.
type HTTPError struct {
	Status int
	Msg    string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg) }

// IsHTTP reports whether err is an answer from the server (as opposed to a network failure).
func IsHTTP(err error) bool {
	var h *HTTPError
	return errors.As(err, &h)
}

// NoRoute reports whether err says that the server does not know the endpoint: it is older than
// this client. A 404 about a thing (an unknown teammate) names it instead.
func NoRoute(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == http.StatusNotFound && h.Msg == http.StatusText(http.StatusNotFound)
}

// AnswerRequired reports whether the server refused a reply for having no answer: one older than
// v0.4.1 does that to a question passed to the operator.
func AnswerRequired(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == http.StatusBadRequest && h.Msg == "answer required"
}

// Do sends in as JSON (nil for no body) and decodes the answer into out (nil to discard).
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(VersionHeader, Version)
	req.Header.Set("User-Agent", "teamx/"+Version)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e api.ErrorResponse
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return &HTTPError{Status: resp.StatusCode, Msg: e.Error}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}
