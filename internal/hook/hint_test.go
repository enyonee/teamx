package hook_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/client"
)

// Claude Code sessions are asked, at start and outside the teammates' data block, to keep
// `teamx inbox --follow --once --session <id>` running in the background; not after compaction
// (the background command keeps running), and never in Codex. A private session gets the hint
// too (following only reads), and so does a session whose server is unreachable.
func TestSessionStartFollowHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"context":"[teamx] Alice is working on the store"}`))
	}))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	as(t, "Bob", "bob@example.com")
	t.Setenv("TEAMX", "")
	t.Setenv("TEAMX_SPOOL", t.TempDir()) // the server-down mark below stays in this test
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	start := func(agent, source string) string {
		return additional(t, mustOut(runAgent(t, c, agent, "SessionStart",
			map[string]any{"session_id": "s-" + source, "cwd": t.TempDir(), "source": source})))
	}
	for _, source := range []string{"startup", "resume", "clear"} {
		ctx := start("claude", source)
		i, j := strings.Index(ctx, "</teamx-team-context>"), strings.Index(ctx, " inbox --follow --once --session s-"+source+"`.")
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
	if ctx := start("claude", "startup"); strings.Contains(ctx, "inbox --follow") || !strings.Contains(ctx, "Alice") {
		t.Fatalf("private session got the follow hint: %s", ctx)
	}
	t.Setenv("TEAMX_PRIVATE", "")
	// an id that is not one plain word is left out of the command line
	odd := additional(t, mustOut(runAgent(t, c, "claude", "SessionStart",
		map[string]any{"session_id": "x; rm -rf /", "cwd": t.TempDir(), "source": "startup"})))
	if !strings.Contains(odd, " inbox --follow --once`.") || strings.Contains(odd, "rm -rf") {
		t.Fatalf("odd session id: %s", odd)
	}
	// server unreachable: no team block, the hint alone (first the failure, then the skip window)
	srv.Close()
	for i := 0; i < 2; i++ {
		ctx := start("claude", "startup")
		if !strings.HasPrefix(ctx, "teamx rule (inbox follow)") || strings.Contains(ctx, "Alice") {
			t.Fatalf("server down, try %d: %q", i, ctx)
		}
	}
}
