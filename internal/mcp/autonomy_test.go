package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/client"
)

// The kind, the initiator and the acceptance reach the server; what the agent leaves out is
// left out, not guessed.
func TestMCPSendsKindAndInitiator(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		_, _ = w.Write([]byte(`{"ok":true}`)) // as a server that knows neither kinds nor agreements
	}))
	defer srv.Close()
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.invalid")
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	s := &Server{Client: &client.Client{URL: srv.URL, HTTP: srv.Client()}, Cwd: t.TempDir(), Session: func() string { return "" }}
	session(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"team_ask","arguments":{"to_user":"bob","question":"q","kind":"agreement","initiator":"agent"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"team_reply","arguments":{"question_id":1,"answer":"a","agreed":true,"initiator":"operator"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"team_ask","arguments":{"to_user":"bob","question":"q"}}}`)
	if len(bodies) != 3 || bodies[0]["kind"] != "agreement" || bodies[0]["initiator"] != "agent" ||
		bodies[1]["agreed"] != true || bodies[1]["initiator"] != "operator" {
		t.Fatalf("%v", bodies)
	}
	if _, has := bodies[2]["initiator"]; has {
		t.Fatalf("initiator guessed: %v", bodies[2])
	}
}

// An older server drops the kind and the acceptance: the agent is told so in the note.
func TestMCPTellsOldServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"question_id":1}`))
	}))
	defer srv.Close()
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.invalid")
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	s := &Server{Client: &client.Client{URL: srv.URL, HTTP: srv.Client()}, Cwd: t.TempDir(), Session: func() string { return "" }}
	for tool, args := range map[string]string{
		"team_ask":   `{"to_user":"bob","question":"q","kind":"fyi"}`,
		"team_reply": `{"question_id":1,"answer":"a","agreed":true}`,
	} {
		out, err := s.call(tool, json.RawMessage(args))
		b, _ := json.Marshal(out)
		if err != nil || !strings.Contains(string(b), "older than this client") {
			t.Fatalf("%s: %s %v", tool, b, err)
		}
	}
}
