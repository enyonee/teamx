package privacy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/enyonee/teamx/internal/spool"
)

// A session is also private when `teamx private on` marked it: no environment variable is
// needed (Claude Desktop sets none). The marks live in spool.StateDir()/private.json
// (session id -> since), next to quiet.json, and are kept for sessionKeep.
const sessionKeep = 30 * 24 * time.Hour

func sessionsPath() string { return filepath.Join(spool.StateDir(), "private.json") }

func sessions() map[string]time.Time {
	m := map[string]time.Time{}
	if b, err := os.ReadFile(sessionsPath()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// SessionOn reports whether `teamx private on` marked this one session private.
func SessionOn(session string) bool {
	if session == "" {
		return false
	}
	_, ok := sessions()[session]
	return ok
}

// SetSession marks one session private or public again.
func SetSession(session string, on bool) error {
	if session == "" {
		return fmt.Errorf("no session id")
	}
	m := sessions()
	now := time.Now()
	for id, since := range m {
		if now.Sub(since) > sessionKeep {
			delete(m, id)
		}
	}
	if on {
		m[session] = now.UTC()
	} else {
		delete(m, session)
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	p := sessionsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", p, os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// WhySession is Why for one agent session: a session marked by `teamx private on` is private
// wherever it works.
func WhySession(cwd, repo, session string) string {
	if SessionOn(session) {
		return "teamx private on for session " + session
	}
	return Why(cwd, repo)
}
