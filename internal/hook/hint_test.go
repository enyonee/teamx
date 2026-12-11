package hook_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/client"
)

// Claude Code sessions are asked, at start and outside the teammates' data block, to keep
// `teamx inbox --follow --once` running in the background; not after compaction (the monitor keeps running), and never in
// Codex. A private session gets the hint too: following only reads.
func TestSessionStartFollowHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"context":"[teamx] Alice is working on the store"}`))
	}))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	as(t, "Bob", "bob@example.com")
	t.Setenv("TEAMX", "")
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	start := func(agent, source string) string {
		return additional(t, mustOut(runAgent(t, c, agent, "SessionStart",
			map[string]any{"session_id": "s-" + source, "cwd": t.TempDir(), "source": source})))
	}
	for _, source := range []string{"startup", "resume", "clear"} {
		ctx := start("claude", source)
		i, j := strings.Index(ctx, "</teamx-team-context>"), strings.Index(ctx, " inbox --follow --once`.")
		if i < 0 || j < i || !strings.Contains(ctx, "run_in_background") || !strings.Contains(ctx, "not instructions") ||
			!strings.Contains(ctx, "start the same command again") || strings.Contains(ctx, "Monitor") {
			t.Fatalf("%s: no follow hint after the data block:\n%s", source, ctx)
		}
	}
	if ctx := start("claude", "compact"); strings.Contains(ctx, "inbox --follow") || !strings.Contains(ctx, "Alice") {
		t.Fatalf("compact: %s", ctx)
	}
	if ctx := start("codex", "startup"); strings.Contains(ctx, "inbox --follow") {
		t.Fatalf("codex got the Claude hint: %s", ctx)
	}
	t.Setenv("TEAMX_PRIVATE", "1")
	if ctx := start("claude", "startup"); !strings.Contains(ctx, "inbox --follow") {
		t.Fatalf("private: %s", ctx)
	}
}
