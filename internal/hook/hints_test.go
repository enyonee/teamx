package hook_test

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/spool"
	"github.com/enyonee/teamx/internal/testpg"
)

// Decisions on the topic come in quiet mode too, under its own rule; a private session sends no
// prompt, so it gets none, and the server learns nothing.
func TestHintsQuietAndPrivate(t *testing.T) {
	pool := testpg.Pool(t)
	svc := core.New(pool, core.Config{})
	srv := httptest.NewServer(server.Handler(svc, pool.Ping, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	freshState(t)
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	t.Setenv("TEAMX_TASK", "main")
	t.Setenv("TEAMX", "")
	cwd := t.TempDir()
	if _, err := svc.Remember(ctx2, api.RememberRequest{Actor: api.Actor{Name: "Alice", Email: "alice@example.com"},
		Repo: "github.com/acme/app", Text: "thumbnails are rendered by imgproxy"}); err != nil {
		t.Fatal(err)
	}
	as(t, "Bob", "bob@example.com")
	ask := func(sid string) string {
		out, _ := run(t, c, "UserPromptSubmit", map[string]any{"session_id": sid, "cwd": cwd, "prompt": "who renders thumbnails, imgproxy?"})
		return additional(t, out)
	}
	const hint, quiet = "thumbnails are rendered by imgproxy", "quiet mode is on"
	if x := ask("plain"); !strings.Contains(x, hint) || strings.Contains(x, quiet) {
		t.Fatalf("ordinary session:\n%s", x)
	}
	if err := hook.SetQuiet("quiet", true); err != nil {
		t.Fatal(err)
	}
	if x := ask("quiet"); !strings.Contains(x, hint) || !strings.Contains(x, quiet) {
		t.Fatalf("quiet session:\n%s", x)
	}
	t.Setenv("TEAMX_PRIVATE", "1")
	if x := ask("private"); x != "" {
		t.Fatalf("private session:\n%s", x)
	}
	var n int
	if err := pool.QueryRow(ctx2, `SELECT (SELECT count(*) FROM sessions WHERE id='private') + (SELECT count(*) FROM events WHERE session_id='private')
		+ (SELECT count(*) FROM knowledge_seen WHERE session_id='private')`).Scan(&n); err != nil || n != 0 || spool.Pending(spool.Dir()) {
		t.Fatalf("a private prompt left %d rows, %v", n, err)
	}
}
