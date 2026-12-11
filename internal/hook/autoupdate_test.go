package hook_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
