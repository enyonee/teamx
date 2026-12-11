package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/spool"
	"github.com/enyonee/teamx/internal/update"
)

// `teamx update --force` reinstalls the release this client already runs (a broken
// installation), never past the server and never back to an older release.
func TestUpdateForce(t *testing.T) {
	e := newUpdateEnv(t)
	version = "v0.3.1" // what the server runs
	out, _, code := e.run(t)
	if code != 0 || e.rs.downloads.Load() != 0 || !strings.Contains(out, "up to date") {
		t.Fatalf("plain update of an up-to-date client: exit %d, downloads %d\n%s", code, e.rs.downloads.Load(), out)
	}
	if err := os.WriteFile(e.exe, []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil { // broken
		t.Fatal(err)
	}
	out, errs, code := e.run(t, "--force")
	if code != 0 || e.rs.downloads.Load() == 0 || !strings.Contains(e.binary(t), "teamx v0.3.1 ") {
		t.Fatalf("--force: exit %d, downloads %d, binary %q\n%s%s", code, e.rs.downloads.Load(), e.binary(t), out, errs)
	}
	mustHave(t, out, "sha256 ok", "reinstalled v0.3.1")
	if st := update.Load(e.state); st.Result != "reinstalled v0.3.1" {
		t.Fatalf("state %+v", st)
	}
	version = "v0.3.2" // ahead of the server: --force does not go back
	if _, errs, code := e.run(t, "--force"); code != 1 || !strings.Contains(errs, "does not go back") {
		t.Fatalf("--force ahead of the server: exit %d: %s", code, errs)
	}
	if _, _, code := e.run(t, "--force", "--check"); code != 2 {
		t.Fatalf("--force --check: exit %d", code)
	}
}

// A server with TEAMX_MIN_CLIENT above this client: doctor says the update is required.
func TestDoctorMinClient(t *testing.T) {
	doctorEnv(t)
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"ok":true,"version":"v0.3.4","min_client":"v0.3.4"}`)
	}))
	defer srv.Close()
	t.Setenv("TEAMX_URL", srv.URL)
	old := version
	t.Cleanup(func() { version = old })
	version = "v0.3.3"
	out, _ := doctor(t)
	mustHave(t, line(t, out, "server"), "fail", "требуется обновление", "v0.3.4")
	version = "v0.3.4"
	out, _ = doctor(t)
	if l := line(t, out, "server"); strings.Contains(l, "требуется") {
		t.Fatalf("an up-to-date client: %s", l)
	}
}

// After an update the MCP server keeps running the old version: doctor names it.
func TestDoctorStaleMCP(t *testing.T) {
	doctorEnv(t)
	state := t.TempDir()
	t.Setenv("TEAMX_STATE_DIR", state)
	old := version
	t.Cleanup(func() { version = old })
	version = "v0.3.3"
	done := update.Register(spool.StateDir(), "mcp", version)
	defer done()
	out, _ := doctor(t)
	mustHave(t, line(t, out, "processes"), "ok", "1 MCP server")
	version = "v0.3.4" // the binary on disk, after the update
	out, _ = doctor(t)
	mustHave(t, line(t, out, "processes"), "warn", "mcp pid", "runs v0.3.3")
	mustHave(t, out, "restart the agent sessions")
}

// An update that replaces the binary stops `inbox --follow` with a line for the agent and
// exit code 0 (the agent starts it again, now the new version).
func TestFollowStopsWhenBinaryReplaced(t *testing.T) {
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", "")
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	exe := filepath.Join(t.TempDir(), "teamx")
	if err := os.WriteFile(exe, []byte("v0.3.3"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldExe := update.Executable
	t.Cleanup(func() { update.Executable = oldExe })
	update.Executable = func() (string, error) { return exe, nil }
	var out syncBuf
	x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &out, now: time.Now}
	done := make(chan error, 1)
	go func() {
		done <- x.inboxCtx(context.Background(), []string{"--follow", "--once", "--session", "s1", "--interval", "1s"})
	}()
	reads := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.reads }
	waitFor(t, func() bool { return reads() >= 1 }, "the first read")
	// what update.Replace does: a new file renamed over the binary
	if err := os.WriteFile(exe+".new", []byte("v0.3.4!"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(exe+".new", exe); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow kept running after the binary was replaced")
	}
	if !strings.Contains(out.String(), "teamx обновлён — перезапусти слежение") {
		t.Fatalf("output: %q", out.String())
	}
}
