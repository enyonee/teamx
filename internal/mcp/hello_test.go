package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
)

// An MCP process names each session it serves once: not before the session is known, again while
// the server does not know it or fails, and never a private one.
func TestAnnounceSession(t *testing.T) {
	f, s, r := helloFast, helloSlow, helloRetry
	helloFast, helloSlow, helloRetry = time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() { helloFast, helloSlow, helloRetry = f, s, r })
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.invalid")
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	t.Setenv("TEAMX_CONFIG", t.TempDir()+"/none.json")
	t.Setenv("TEAMX_PRIVATE", "")
	seen := make(chan string, 100)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var h api.MCPHello
		_ = json.NewDecoder(r.Body).Decode(&h)
		if r.URL.Path != "/v1/mcp" || h.Actor.Agent != "claude" || r.Header.Get(client.VersionHeader) == "" {
			t.Errorf("%s %+v", r.URL.Path, h)
		}
		switch n.Add(1) {
		case 1:
			http.NotFound(w, r)
		case 2:
			_, _ = w.Write([]byte(`{"recorded":false}`))
		default:
			_, _ = w.Write([]byte(`{"recorded":true}`))
			seen <- h.SessionID
		}
	}))
	defer srv.Close()
	var sid atomic.Value
	sid.Store("")
	run := func() (*Server, func()) {
		x := &Server{Client: &client.Client{URL: srv.URL, HTTP: srv.Client()}, Cwd: t.TempDir(), Agent: "claude",
			Session: func() string { return sid.Load().(string) }}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { x.Announce(ctx); close(done) }()
		return x, func() { cancel(); <-done }
	}
	next := func(want string) {
		t.Helper()
		select {
		case got := <-seen:
			if got != want {
				t.Fatalf("named %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%q was not named", want)
		}
	}
	quiet := func(want int32) {
		t.Helper()
		time.Sleep(50 * time.Millisecond)
		if got := n.Load(); got != want {
			t.Fatalf("%d requests, want %d", got, want)
		}
	}
	_, stop := run()
	quiet(0)
	sid.Store("one")
	next("one")
	quiet(3)
	sid.Store("two")
	next("two")
	quiet(4)
	stop()
	t.Setenv("TEAMX_PRIVATE", "1")
	_, stop = run()
	quiet(4)
	stop()
}
