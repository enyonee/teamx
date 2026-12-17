package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/privacy"
)

// `teamx private on` in a running public session: the server learns that the session is over
// (so teammates' questions go to another one) and nothing else; a session that was private
// before is never mentioned to the server.
func TestPrivateOnClosesSharedSession(t *testing.T) {
	var mu sync.Mutex
	var got []api.Event
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev api.Event
		_ = json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	t.Setenv("TEAMX", "")
	t.Setenv("TEAMX_URL", srv.URL)
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_PRIVATE", "")
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	cwd := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		var out, errw bytes.Buffer
		if err := privateCmd(args, &out, &errw, cwd); err != nil {
			t.Fatalf("private %v: %v", args, err)
		}
		return out.String()
	}
	run("on", "--session", "s1")
	if len(got) != 1 || got[0].Type != api.SessionEnd || got[0].SessionID != "s1" || got[0].Reason != "private" ||
		got[0].Actor.Email != "alice@example.com" {
		t.Fatalf("events after private on: %+v", got)
	}
	if e := got[0]; e.Repo != "" || e.Task != "" || e.Cwd != "" || e.Text != "" || e.Transcript != "" {
		t.Fatalf("the closing event says more than it must: %+v", e)
	}
	run("on", "--session", "s1") // already private
	t.Setenv("TEAMX_PRIVATE", "1")
	run("on", "--session", "s2") // private by its environment: the server never knew it
	t.Setenv("TEAMX_PRIVATE", "")
	run("off", "--session", "s1")
	if len(got) != 1 {
		t.Fatalf("a private session reached the server: %+v", got[1:])
	}
	// an unreachable server: the mark stands and the command says what is left
	srv.Close()
	if out := run("on", "--session", "s3"); !privacy.SessionOn("s3") || !strings.Contains(out, "could not be told") {
		t.Fatalf("offline: on=%v %q", privacy.SessionOn("s3"), out)
	}
}

// The inbox follow command of a session stops when the session is private: at start (a command
// started by an older client's hint) and while it runs. A question is then printed nowhere.
func TestFollowStopsInPrivateSession(t *testing.T) {
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_QUIET", "")
	t.Setenv("TEAMX_PRIVATE", "")
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	var out, errw syncBuf
	x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
	done := make(chan error, 1)
	follow := func(sid string) {
		go func() {
			done <- x.inboxCtx(context.Background(), []string{"--follow", "--once", "--session", sid, "--interval", "1s"})
		}()
	}
	wait := func(what string) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil || !strings.Contains(errw.String(), "this session is private") || out.String() != "" {
				t.Fatalf("%s: err %v, stderr %q, stdout %q", what, err, errw.String(), out.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the follower kept running", what)
		}
	}
	if err := privacy.SetSession("s1", true); err != nil {
		t.Fatal(err)
	}
	follow("s1")
	wait("marked before start")
	errw = syncBuf{}
	follow("s2")
	time.Sleep(200 * time.Millisecond)
	_ = privacy.SetSession("s2", true)
	wait("marked while running")
	errw = syncBuf{}
	t.Setenv("TEAMX_PRIVATE", "1")
	follow("s3")
	wait("private by environment")
}

// What counts is the session's own directory, as its hooks recorded it, not the one where the
// follow command starts: an agent's shell moves around.
func TestFollowPrivacyIsOfTheSessionsDirectory(t *testing.T) {
	state, secret, open := t.TempDir(), t.TempDir(), t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("TEAMX_STATE_DIR", state)
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", cfg)
	t.Setenv("TEAMX_QUIET", "")
	t.Setenv("TEAMX_PRIVATE", "")
	b, _ := json.Marshal(map[string]any{"private_paths": []string{secret}})
	if err := os.WriteFile(cfg, b, 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal([]hook.RecentSession{
		{Session: "hidden", Agent: "claude", Cwd: secret, Seen: time.Now().UTC()},
		{Session: "shared", Agent: "claude", Cwd: open, Seen: time.Now().UTC()},
	})
	if err := os.WriteFile(filepath.Join(state, "sessions.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	for sid, c := range map[string]struct {
		cwd     string
		private bool
	}{"hidden": {open, true}, "shared": {secret, false}} {
		var out, errw syncBuf
		x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: c.cwd, out: &out, errw: &errw, now: time.Now}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_ = x.inboxCtx(ctx, []string{"--follow", "--once", "--session", sid, "--interval", "1s"})
		cancel()
		if got := strings.Contains(errw.String(), "this session is private"); got != c.private {
			t.Errorf("session %s followed from %s: private=%v, want %v (%q)", sid, c.cwd, got, c.private, errw.String())
		}
	}
}
