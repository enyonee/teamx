package update

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Interval is how often the SessionStart hook starts the automatic check.
const Interval = 6 * time.Hour

// Retry is how soon after a check the server asked for (the client is older than the server)
// another such check may start: an update that failed is retried at most this often, while
// one that succeeded makes the next hook run the new version, which the server asks nothing.
const Retry = 10 * time.Minute

// lockLife is how long an update may hold the lock before another one takes it over.
const lockLife = 15 * time.Minute

// State is what the last check and update left in the state directory (teamx doctor shows it).
type State struct {
	// CheckedAt is when the last check started (the hook sets it before it starts one).
	CheckedAt time.Time `json:"checked_at"`
	// NowAt is when the hook last started a check because the server asked for it.
	NowAt time.Time `json:"now_at,omitzero"`
	// Wanted is the version the server last asked for ("" when none); Required that the server
	// named this client below its minimum version.
	Wanted   string `json:"wanted,omitempty"`
	Required bool   `json:"required,omitempty"`
	// FinishedAt is when the last check or update ended.
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Current    string    `json:"current,omitempty"`
	Latest     string    `json:"latest,omitempty"`
	Server     string    `json:"server,omitempty"`
	// Result: "up to date", "updated vX -> vY", "checked" (update --check) and the like.
	Result string `json:"result,omitempty"`
	// Error is the last check's or update's failure ("" after a success).
	Error string `json:"error,omitempty"`
}

// StatePath is the state file in dir.
func StatePath(dir string) string { return filepath.Join(dir, "update.json") }

// LogPath is the log of the detached automatic updates in dir.
func LogPath(dir string) string { return filepath.Join(dir, "update.log") }

// Load reads the state (zero when there is none).
func Load(dir string) State {
	var s State
	if b, err := os.ReadFile(StatePath(dir)); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// Save writes the state atomically.
func Save(dir string, s State) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := fmt.Sprintf("%s.%d.tmp", StatePath(dir), os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, StatePath(dir))
}

// Claim decides whether a session start should start the automatic check now: the last one
// started at least Interval ago, Retry ago when it failed (or the clock went back). It records the start, so the other
// hooks of the next Interval do not start another.
func Claim(dir string, now time.Time) bool {
	s := Load(dir)
	wait := Interval
	if s.Error != "" {
		wait = Retry // the last check or update failed (a dropped download): retry sooner
	}
	if !s.CheckedAt.IsZero() && now.Sub(s.CheckedAt) < wait && s.CheckedAt.Before(now.Add(time.Hour)) {
		return false
	}
	s.CheckedAt = now
	return Save(dir, s) == nil
}

// ClaimNow decides whether a hook whose server asked for version wanted should start the
// check now, past Interval: at most once per Retry (or when the clock went back). It records the
// start and the server's request (doctor shows it).
func ClaimNow(dir string, now time.Time, wanted string, required bool) bool {
	s := Load(dir)
	s.Wanted, s.Required = wanted, required
	if !s.NowAt.IsZero() && now.Sub(s.NowAt) < Retry && s.NowAt.Before(now.Add(time.Hour)) {
		_ = Save(dir, s)
		return false
	}
	s.NowAt, s.CheckedAt = now, now
	return Save(dir, s) == nil
}

// Enabled reports whether automatic updates are on: TEAMX_AUTOUPDATE=0/off/false/no or
// "autoupdate": false in the config (cfg) turn them off; TEAMX_AUTOUPDATE=1 turns them on.
func Enabled(cfg *bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TEAMX_AUTOUPDATE"))) {
	case "0", "off", "false", "no":
		return false
	case "1", "on", "true", "yes":
		return true
	}
	return cfg == nil || *cfg
}

// Lock takes the update lock in dir (one update at a time); release removes it. false when a
// live update holds it.
func Lock(dir string, alive func(int) bool) (release func(), ok bool) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false
	}
	p := filepath.Join(dir, "update.lock")
	for range 2 {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()))
			f.Close()
			return func() { _ = os.Remove(p) }, true
		}
		b, rerr := os.ReadFile(p)
		st, serr := os.Stat(p)
		if rerr != nil || serr != nil {
			return nil, false
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if pid > 0 && alive(pid) && time.Since(st.ModTime()) < lockLife {
			return nil, false
		}
		_ = os.Remove(p) // a dead or stuck update's lock
	}
	return nil, false
}

// OpenLog opens the log of automatic updates for appending; a log over 256 KB starts afresh.
func OpenLog(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	p := LogPath(dir)
	flag := os.O_APPEND | os.O_CREATE | os.O_WRONLY
	if st, err := os.Stat(p); err == nil && st.Size() > 256<<10 {
		flag |= os.O_TRUNC
	}
	return os.OpenFile(p, flag, 0o600)
}
