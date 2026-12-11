package hook_test

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/privacy"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/testpg"
)

// `teamx private on` makes one session private without an environment variable: its later
// hooks publish nothing, another session stays public, and the teamx block tells the agent
// how to turn it on.
func TestPrivateOneSessionWithoutEnv(t *testing.T) {
	pool := testpg.Pool(t)
	svc := core.New(pool, core.Config{})
	srv := httptest.NewServer(server.Handler(svc, pool.Ping, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	t.Setenv("TEAMX_TASK", "main")
	t.Setenv("TEAMX", "")
	t.Setenv("TEAMX_PRIVATE", "")
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	cwd := t.TempDir()

	as(t, "Alice", "alice@example.com")
	run(t, c, "SessionStart", map[string]any{"session_id": "a1", "cwd": cwd})
	run(t, c, "UserPromptSubmit", map[string]any{"session_id": "a1", "cwd": cwd, "prompt": "public work on invoices"})
	as(t, "Bob", "bob@example.com")
	out, _ := run(t, c, "SessionStart", map[string]any{"session_id": "b1", "cwd": cwd})
	if !strings.Contains(out, "teamx private on --session b1") || !strings.Contains(out, "приватно") {
		t.Fatalf("no private hint in the block: %s", out)
	}
	if err := privacy.SetSession("b1", true); err != nil {
		t.Fatal(err)
	}
	run(t, c, "UserPromptSubmit", map[string]any{"session_id": "b1", "cwd": cwd, "prompt": "secret plan zebra"})
	run(t, c, "SessionStart", map[string]any{"session_id": "b2", "cwd": cwd})
	run(t, c, "UserPromptSubmit", map[string]any{"session_id": "b2", "cwd": cwd, "prompt": "public plan giraffe"})
	if hits, _ := svc.Search(ctx2, "zebra", "", 0); len(hits.Hits) != 0 {
		t.Fatalf("a private session's text is searchable: %+v", hits)
	}
	if hits, _ := svc.Search(ctx2, "giraffe", "", 0); len(hits.Hits) != 1 {
		t.Fatalf("the other session is not public: %+v", hits)
	}
	if err := privacy.SetSession("b1", false); err != nil || privacy.SessionOn("b1") {
		t.Fatalf("off: %v", err)
	}
}
