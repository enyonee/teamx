package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/privacy"
)

// Session A was seen here 40 s ago, session B now; A's agent runs `teamx private on` without
// --session. The latest session seen is B, so a guess would make the neighbour private and
// leave A public: the command refuses and lists both, and with --session A it marks A only.
func TestPrivateOnPicksNoNeighbour(t *testing.T) {
	state := t.TempDir()
	t.Setenv("TEAMX_STATE_DIR", state)
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_PRIVATE", "")
	t.Setenv("TEAMX_URL", "http://127.0.0.1:1") // no server: the mark is local
	cwd := t.TempDir()
	now := time.Now().UTC()
	b, _ := json.Marshal([]hook.RecentSession{
		{Session: "sess-b", Agent: "claude", Cwd: cwd, Seen: now},
		{Session: "sess-a", Agent: "claude", Cwd: cwd, Seen: now.Add(-40 * time.Second)},
	})
	if err := os.WriteFile(filepath.Join(state, "sessions.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errw bytes.Buffer
	err := privateCmd([]string{"on"}, &out, &errw, cwd)
	if err == nil || !strings.Contains(err.Error(), "sess-a") || !strings.Contains(err.Error(), "sess-b") ||
		!strings.Contains(err.Error(), "--session") {
		t.Fatalf("on without --session among two sessions: %v %q", err, out.String())
	}
	if privacy.SessionOn("sess-a") || privacy.SessionOn("sess-b") {
		t.Fatal("a session was marked by a guess")
	}
	if hook.WhyHere(cwd, "r") != "" {
		t.Fatal("nothing is private yet")
	}
	out.Reset()
	if err := privateCmd([]string{"status"}, &out, &errw, cwd); err != nil ||
		strings.Count(out.String(), "private mode off") != 2 {
		t.Fatalf("status: %v %q", err, out.String())
	}
	if err := privateCmd([]string{"on", "--session", "sess-a"}, &out, &errw, cwd); err != nil {
		t.Fatal(err)
	}
	if !privacy.SessionOn("sess-a") || privacy.SessionOn("sess-b") {
		t.Fatal("--session sess-a must mark A only")
	}
	// writes from this directory without a session of their own (MCP, CLI) are refused while
	// any session here is private
	if why := hook.WhyHere(cwd, "r"); !strings.Contains(why, "sess-a") {
		t.Fatalf("WhyHere: %q", why)
	}
	if why := hook.WhyHere(filepath.Join(cwd, "sub"), "r"); why == "" {
		t.Fatal("a subdirectory of a private session's directory is private too")
	}
	if why := hook.WhyHere(t.TempDir(), "r"); why != "" {
		t.Fatalf("another directory: %q", why)
	}
}

// With one session seen here the command needs no --session.
func TestPrivateOnOnlySessionHere(t *testing.T) {
	state := t.TempDir()
	t.Setenv("TEAMX_STATE_DIR", state)
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_PRIVATE", "")
	t.Setenv("TEAMX_URL", "http://127.0.0.1:1") // no server: the mark is local
	cwd, other := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	b, _ := json.Marshal([]hook.RecentSession{
		{Session: "elsewhere", Agent: "codex", Cwd: other, Seen: now},
		{Session: "mine", Agent: "claude", Cwd: cwd, Seen: now.Add(-time.Minute)},
	})
	if err := os.WriteFile(filepath.Join(state, "sessions.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errw bytes.Buffer
	if err := privateCmd([]string{"on"}, &out, &errw, cwd); err != nil || !privacy.SessionOn("mine") || privacy.SessionOn("elsewhere") {
		t.Fatalf("on: %v %q", err, out.String())
	}
	if err := privateCmd([]string{"off"}, &out, &errw, t.TempDir()); err == nil {
		t.Fatal("no session seen in an empty directory: must refuse, not take the latest one anywhere")
	}
}
