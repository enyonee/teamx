package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/privacy"
)

// The MCP server cannot tell which of the sessions in its directory it serves: session A
// (seen 40 s ago) is private, session B (seen now) is not, and the server, started in their
// directory, refuses every write while reading still works.
func TestMCPRefusesWritesWhenAnySessionHereIsPrivate(t *testing.T) {
	var writes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes++
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	state := t.TempDir()
	t.Setenv("TEAMX_STATE_DIR", state)
	t.Setenv("TEAMX_PRIVATE", "")
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	cwd := t.TempDir()
	now := time.Now().UTC()
	b, _ := json.Marshal([]hook.RecentSession{
		{Session: "sess-b", Agent: "claude", Cwd: cwd, Seen: now},
		{Session: "sess-a", Agent: "claude", Cwd: cwd, Seen: now.Add(-40 * time.Second)},
	})
	if err := os.WriteFile(filepath.Join(state, "sessions.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := privacy.SetSession("sess-a", true); err != nil {
		t.Fatal(err)
	}
	s := &Server{Client: &client.Client{URL: srv.URL, HTTP: srv.Client()}, Cwd: cwd, Agent: "claude"}
	call := func(name, args string) rpc {
		return session(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)[0]
	}
	for name, args := range map[string]string{"team_remember": `{"text":"secret plan"}`,
		"team_ask": `{"to_user":"bob","question":"q"}`, "team_reply": `{"question_id":1,"answer":"a"}`} {
		r := call(name, args)
		if !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "sess-a") {
			t.Fatalf("%s must be refused while session A here is private: %+v", name, r.Result)
		}
	}
	if writes != 0 {
		t.Fatalf("%d writes reached the server", writes)
	}
	if r := call("team_handoff", `{}`); r.Result.IsError {
		t.Fatalf("reading must still work: %+v", r.Result)
	}
	// A public again: writes go through
	if err := privacy.SetSession("sess-a", false); err != nil {
		t.Fatal(err)
	}
	if r := call("team_remember", `{"text":"public note"}`); r.Result.IsError || writes != 1 {
		t.Fatalf("public remember: %+v (%d writes)", r.Result, writes)
	}
}
