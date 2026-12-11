package hook_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/update"
)

// A session start of a release build starts the detached update check at most once per
// update.Interval, never for a dev build, never when turned off, and without waiting for it.
func TestSessionStartStartsUpdaterThrottled(t *testing.T) {
	state := t.TempDir()
	t.Setenv("TEAMX_STATE_DIR", state)
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_AUTOUPDATE", "")
	as(t, "Alice", "alice@example.com")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(client.VersionHeader); got != client.Version {
			t.Errorf("version header %q, want %q", got, client.Version)
		}
		_, _ = w.Write([]byte(`{"context":""}`))
	}))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	start := func() int64 {
		before := updaters.Load()
		run(t, c, "SessionStart", map[string]any{"session_id": "u1", "cwd": t.TempDir(), "source": "startup"})
		return updaters.Load() - before
	}
	old := client.Version
	t.Cleanup(func() { client.Version = old })

	client.Version = "dev"
	if n := start(); n != 0 {
		t.Fatalf("dev build started %d updaters", n)
	}
	client.Version = "v0.3.1"
	if n := start(); n != 1 {
		t.Fatalf("first session start: %d updaters, want 1", n)
	}
	if n := start(); n != 0 {
		t.Fatalf("second session start within the interval: %d updaters, want 0", n)
	}
	// the interval passes
	s := update.Load(state)
	s.CheckedAt = time.Now().Add(-update.Interval - time.Minute)
	if err := update.Save(state, s); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEAMX_AUTOUPDATE", "0")
	if n := start(); n != 0 {
		t.Fatalf("TEAMX_AUTOUPDATE=0: %d updaters", n)
	}
	t.Setenv("TEAMX_AUTOUPDATE", "")
	if err := os.WriteFile(os.Getenv("TEAMX_CONFIG"), []byte(`{"autoupdate": false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := start(); n != 0 {
		t.Fatalf(`"autoupdate": false: %d updaters`, n)
	}
	if err := os.Remove(os.Getenv("TEAMX_CONFIG")); err != nil {
		t.Fatal(err)
	}
	if n := start(); n != 1 {
		t.Fatalf("after the interval: %d updaters, want 1", n)
	}
}

// A server that names this client outdated (client_update) makes the hook start the update at
// once, past the 6-hour interval, on session starts and on prompts; a failed update is retried
// at most every update.Retry; TEAMX_AUTOUPDATE=0 still turns it off; a server that is not
// newer than the client starts nothing.
func TestOutdatedClientUpdatesAtOnce(t *testing.T) {
	state := t.TempDir()
	t.Setenv("TEAMX_STATE_DIR", state)
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_AUTOUPDATE", "")
	as(t, "Alice", "alice@example.com")
	var advice atomic.Value
	advice.Store(`{"version":"v0.3.4"}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"context":"","client_update":` + advice.Load().(string) + `}`))
	}))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	old := client.Version
	t.Cleanup(func() { client.Version = old })
	client.Version = "v0.3.3"
	// the 6-hour check ran a moment ago: only the server's advice can start one now
	if err := update.Save(state, update.State{CheckedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	hookRun := func(event string) int64 {
		before := updaters.Load()
		in := map[string]any{"session_id": "f1", "cwd": cwd, "source": "startup", "prompt": "go on"}
		run(t, c, event, in)
		return updaters.Load() - before
	}
	if n := hookRun("SessionStart"); n != 1 {
		t.Fatalf("outdated client at session start: %d updaters, want 1 at once", n)
	}
	if st := update.Load(state); st.Wanted != "v0.3.4" || st.Required || st.NowAt.IsZero() {
		t.Fatalf("state after the advice: %+v", st)
	}
	// the update failed (the hook still runs v0.3.3): no new start for update.Retry
	for _, ev := range []string{"UserPromptSubmit", "SessionStart", "UserPromptSubmit"} {
		if n := hookRun(ev); n != 0 {
			t.Fatalf("%s within %s of the last try: %d updaters", ev, update.Retry, n)
		}
	}
	s := update.Load(state)
	s.NowAt = time.Now().Add(-update.Retry - time.Second)
	_ = update.Save(state, s)
	advice.Store(`{"version":"v0.3.4","required":true}`)
	if n := hookRun("UserPromptSubmit"); n != 1 {
		t.Fatalf("a prompt %s after the failed try: %d updaters, want 1", update.Retry, n)
	}
	if st := update.Load(state); !st.Required {
		t.Fatalf("required not recorded: %+v", st)
	}
	s = update.Load(state)
	s.NowAt = time.Time{}
	_ = update.Save(state, s)
	t.Setenv("TEAMX_AUTOUPDATE", "0")
	if n := hookRun("UserPromptSubmit"); n != 0 {
		t.Fatalf("TEAMX_AUTOUPDATE=0: %d updaters", n)
	}
	t.Setenv("TEAMX_AUTOUPDATE", "")
	// the update succeeded: the next hook runs the new version, which the advice names
	client.Version = "v0.3.4"
	if n := hookRun("UserPromptSubmit"); n != 0 {
		t.Fatalf("client already on the advised version: %d updaters", n)
	}
	client.Version = "dev"
	if n := hookRun("UserPromptSubmit"); n != 0 {
		t.Fatalf("dev build: %d updaters", n)
	}
}
