package hook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/privacy"
	"github.com/enyonee/teamx/internal/proc"
	"github.com/enyonee/teamx/internal/spool"
)

// Small client state that is not an event lives in spool.StateDir(), never in the spool:
//
//	quiet.json        sessions in quiet mode (teamx quiet on): id -> since
//	sessions.json     the latest agent sessions seen by the hooks, for `teamx quiet` without --session
//	precheck/<h>.json files a session was already warned about before an edit
//
// Every write is best effort: a missing or unreadable file only loses the convenience.

// stateKeep bounds how long entries of quiet.json and sessions.json are kept.
const stateKeep = 30 * 24 * time.Hour

// sessionsKeep is how many recent sessions sessions.json remembers.
const sessionsKeep = 50

func readJSON(path string, v any) bool {
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, v) == nil
}

// writeJSON writes v atomically (a temporary file in the same directory, then a rename).
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func stateHash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// ---------------------------------------------------------------- quiet mode

// QuietEnv reports whether TEAMX_QUIET turns quiet mode on for every session of this process.
func QuietEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TEAMX_QUIET"))) {
	case "1", "on", "true", "yes":
		return true
	}
	return false
}

// QuietGlobal reports whether quiet mode is on for every session: TEAMX_QUIET or "quiet": true
// in the client config.
func QuietGlobal() bool { return QuietEnv() || client.LoadConfig().Quiet }

func quietPath() string { return filepath.Join(spool.StateDir(), "quiet.json") }

func quietSessions() map[string]time.Time {
	m := map[string]time.Time{}
	readJSON(quietPath(), &m)
	return m
}

// QuietSession reports whether quiet mode is on for this one session (teamx quiet on).
func QuietSession(session string) bool {
	if session == "" {
		return false
	}
	_, ok := quietSessions()[session]
	return ok
}

// Quiet reports whether the session reacts to teammates quietly: no inbox-follow hint, no
// follow wake-ups, no answers of its own; questions still wait in the inbox.
func Quiet(session string) bool { return QuietGlobal() || QuietSession(session) }

// SetQuiet turns quiet mode on or off for one session.
func SetQuiet(session string, on bool) error {
	if session == "" {
		return fmt.Errorf("no session id")
	}
	m := quietSessions()
	now := time.Now()
	for id, since := range m {
		if now.Sub(since) > stateKeep {
			delete(m, id)
		}
	}
	if on {
		m[session] = now.UTC()
	} else {
		delete(m, session)
	}
	return writeJSON(quietPath(), m)
}

// ---------------------------------------------------------------- recent sessions

// RecentSession is one agent session the hooks saw.
type RecentSession struct {
	Session string    `json:"session"`
	Agent   string    `json:"agent"`
	Cwd     string    `json:"cwd"`
	Seen    time.Time `json:"seen"`
	// PIDs: the processes above the hook, its parent first (one of them is the agent's)
	PIDs []int `json:"pids,omitempty"`
}

// hookAncestors bounds how many processes above a hook are recorded: the agent runs the hook
// directly or through a shell.
const hookAncestors = 4

// ancestors lists the processes above the hook (a variable for tests).
var ancestors = func() []int { return proc.Ancestors(hookAncestors) }

// AgentSession returns the session of agent whose hook ran most recently under process pid (the
// agent's process: the MCP server's parent), or "" when no hook of agent ran under it. The MCP
// server cannot see which session calls it; the agent's hooks can, and run under the same
// process. An agent process with several sessions at once (a gateway) gets the latest active.
//
// The hooks of the agent itself run right under it, directly or through a shell; an agent
// started inside it (a `claude -p` run by its shell tool) has it further up and does not count.
func AgentSession(agent string, pid int) string {
	if pid <= 1 {
		return ""
	}
	for _, s := range RecentSessions() { // the latest first
		if i := slices.Index(s.PIDs, pid); s.Agent == agent && i >= 0 && i <= 1 {
			return s.Session
		}
	}
	return ""
}

func sessionsPath() string { return filepath.Join(spool.StateDir(), "sessions.json") }

// RecentSessions lists the sessions the hooks saw, the most recent first.
func RecentSessions() []RecentSession {
	var list []RecentSession
	readJSON(sessionsPath(), &list)
	sort.SliceStable(list, func(i, j int) bool { return list[i].Seen.After(list[j].Seen) })
	return list
}

// SessionSeen returns what the hooks recorded about one session (its own directory, not the one
// a shell of it moved to).
func SessionSeen(session string) (RecentSession, bool) {
	for _, s := range RecentSessions() {
		if session != "" && s.Session == session {
			return s, true
		}
	}
	return RecentSession{}, false
}

// rememberSession records that a hook of agent ran for session in cwd; at most once a minute
// per session, so busy sessions do not rewrite the file on every tool call.
//
// It also records the processes above the hook (see AgentSession). The file is rewritten when
// another session of the same agent process was seen later (a new conversation in the same
// process), so the latest session of a process is always first.
func rememberSession(agent, session, cwd string) {
	if session == "" {
		return
	}
	list := RecentSessions()
	now := time.Now().UTC()
	pids := ancestors()
	for _, s := range list {
		if s.Agent != agent || !slices.ContainsFunc(s.PIDs, func(p int) bool { return slices.Contains(pids, p) }) {
			continue
		}
		// the latest session seen under these processes
		if s.Session == session && s.Cwd == cwd && now.Sub(s.Seen) < time.Minute {
			return
		}
		break
	}
	out := []RecentSession{{Session: session, Agent: agent, Cwd: cwd, Seen: now, PIDs: pids}}
	for _, s := range list {
		if s.Session == session || now.Sub(s.Seen) > stateKeep || len(out) >= sessionsKeep {
			continue
		}
		out = append(out, s)
	}
	_ = writeJSON(sessionsPath(), out)
}

// SessionsHere lists the sessions the hooks saw in cwd or a directory above it, the most
// recent first, each session once.
func SessionsHere(cwd string) []RecentSession {
	if cwd == "" {
		return nil
	}
	c := filepath.Clean(cwd)
	var out []RecentSession
	seen := map[string]bool{}
	for _, s := range RecentSessions() {
		if s.Cwd == "" || seen[s.Session] {
			continue
		}
		d := filepath.Clean(s.Cwd)
		if c == d || strings.HasPrefix(c, d+string(filepath.Separator)) {
			seen[s.Session] = true
			out = append(out, s)
		}
	}
	return out
}

// WhyHere is the reason something sent from cwd without a session of its own (the MCP server,
// a teamx command) must stay on this machine, or "" when nothing is private: the directory or
// repository is private, or any session seen here was marked by `teamx private on`. Which of
// the sessions here the sender belongs to cannot be told, so one private session is enough.
func WhyHere(cwd, repo string) string {
	if why := privacy.Why(cwd, repo); why != "" {
		return why
	}
	for _, s := range SessionsHere(cwd) {
		if privacy.SessionOn(s.Session) {
			return "teamx private on for session " + s.Session + ", seen in " + s.Cwd +
				" (`teamx private off --session " + s.Session + "` ends it)"
		}
	}
	return ""
}

// GuessSession picks the session `teamx quiet` means without --session: the most recent one
// whose directory is cwd or contains it, else the most recent one seen at all.
func GuessSession(cwd string) (RecentSession, bool) {
	list := RecentSessions()
	if len(list) == 0 {
		return RecentSession{}, false
	}
	if cwd != "" {
		c := filepath.Clean(cwd)
		for _, s := range list {
			if s.Cwd != "" && filepath.Clean(s.Cwd) == c {
				return s, true
			}
		}
		for _, s := range list {
			if s.Cwd != "" && strings.HasPrefix(c, filepath.Clean(s.Cwd)+string(filepath.Separator)) {
				return s, true
			}
		}
	}
	return list[0], true
}
