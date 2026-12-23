package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A server older than the client ignores what it does not know: the client says what became of
// the message instead of reporting a success, or a stored answer that was dropped.
func TestOldServer(t *testing.T) {
	reply := `{"ok":true,"question_id":1}`
	mux := http.NewServeMux() // GET /v1/stats: 404, as from any older server
	mux.HandleFunc("POST /v1/reply", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(reply)) })
	mux.HandleFunc("POST /v1/ask", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"question_id":1,"to_user":"alice@example.com","auto_answer":"","answered_by":"none","sources":[]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	e := &tenv{srv: srv, cwd: t.TempDir()}
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	e.as(t, "Bob", "bob@example.com")
	run := func(cmd string, args ...string) string {
		t.Helper()
		out, err := e.run(t, cmd, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := run("reply", "1", "fine"); !strings.Contains(out, "Answered question #1") || strings.Contains(out, "older") {
		t.Fatalf("a plain answer: %s", out)
	}
	mustHave(t, run("reply", "1", "fine", "--agreed"), "older than this client", "no decision was recorded")
	reply = `{"ok":true,"question_id":1,"already_answered":true}`
	if out := run("reply", "1", "second"); !strings.Contains(out, "NOT stored") || strings.Contains(out, "already has this answer") {
		t.Fatalf("a dropped answer: %s", out)
	}
	for _, kind := range []string{"fyi", "agreement"} {
		mustHave(t, run("ask", "alice", "x", "--kind", kind), "knows no kind "+kind, "ordinary question")
	}
	if out := run("ask", "alice", "x"); strings.Contains(out, "older") {
		t.Fatalf("a question: %s", out)
	}
	if _, err := e.run(t, "stats"); err == nil || !strings.Contains(err.Error(), "has no stats") {
		t.Fatalf("stats: %v", err)
	}
}
