package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/hook"

	_ "github.com/enyonee/teamx/internal/adapter/claude"
	_ "github.com/enyonee/teamx/internal/adapter/codex"
	_ "github.com/enyonee/teamx/internal/adapter/hermes"
)

// The tools that write name the calling session (session_id) when it is known, and leave it
// out when it is not (the server then chooses, as before).
func TestMCPSendsSession(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.invalid")
	t.Setenv("TEAMX_HOST", "h")
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	calls := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"team_ask","arguments":{"to_user":"bob","question":"q?"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"team_reply","arguments":{"question_id":1,"answer":"a"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"team_remember","arguments":{"text":"Decision: x"}}}`,
	}
	for _, sid := range []string{"cd74bc31-4c83", ""} {
		bodies = nil
		s := &Server{Client: &client.Client{URL: srv.URL, HTTP: srv.Client()}, Cwd: t.TempDir(), Agent: "claude",
			Session: func() string { return sid }}
		session(t, s, calls...)
		if len(bodies) != 3 {
			t.Fatalf("requests: %v", bodies)
		}
		for _, b := range bodies {
			got, has := b["session_id"]
			if (sid == "" && has) || (sid != "" && got != sid) {
				t.Fatalf("session %q: body %v", sid, b)
			}
		}
	}
}

// AgentSession: the latest session whose hook ran under this process's parent (the agent),
// else the agent's environment variable, else none.
func TestAgentSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TEAMX_STATE_DIR", dir)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("HERMES_SESSION_ID", "")
	if got := AgentSession("claude"); got != "" {
		t.Fatalf("nothing recorded: %q", got)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "from-env")
	t.Setenv("HERMES_SESSION_ID", "20261211_130037_ab12cd")
	if got := AgentSession("claude"); got != "from-env" {
		t.Fatalf("env: %q", got)
	}
	if got := AgentSession("hermes"); got != "ab12cd_20261211_130037" {
		t.Fatalf("hermes env: %q", got)
	}
	if got := AgentSession("codex"); got != "" {
		t.Fatalf("codex: %q", got)
	}
	now := time.Now().UTC()
	const pp = 4241
	old := parentPID
	parentPID = func() int { return pp }
	t.Cleanup(func() { parentPID = old })
	list := []hook.RecentSession{
		{Session: "nested", Agent: "claude", Seen: now, PIDs: []int{999999, 999998, pp}},
		{Session: "after-clear", Agent: "claude", Seen: now.Add(-time.Minute), PIDs: []int{999997, pp}},
		{Session: "codex-one", Agent: "codex", Seen: now, PIDs: []int{pp}},
		{Session: "before-clear", Agent: "claude", Seen: now.Add(-time.Hour), PIDs: []int{pp}},
	}
	b, _ := json.Marshal(list)
	if err := os.WriteFile(filepath.Join(dir, "sessions.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	// the hooks' record wins over the variable (a new conversation in the same process): the
	// latest session whose hook ran directly or through a shell under the parent; a nested
	// agent's session (its hook ran further below) does not count
	if got := AgentSession("claude"); got != "after-clear" {
		t.Fatalf("hooks: %q", got)
	}
	if got := AgentSession("codex"); got != "codex-one" {
		t.Fatalf("codex hooks: %q", got)
	}
	// only a nested agent ran hooks under the parent: not its session, the variable
	list = list[:1]
	b, _ = json.Marshal(list)
	if err := os.WriteFile(filepath.Join(dir, "sessions.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := AgentSession("claude"); got != "from-env" {
		t.Fatalf("nested only: %q", got)
	}
}
