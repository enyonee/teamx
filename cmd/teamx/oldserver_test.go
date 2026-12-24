package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A server older than the client ignores what it does not know: the client says what became of
// the message instead of reporting a success, or a stored answer that was dropped.
func TestOldServer(t *testing.T) {
	reply, asked := `{"ok":true,"question_id":1}`, 0
	mux := http.NewServeMux() // GET /v1/stats: 404, as from any older server
	mux.HandleFunc("POST /v1/reply", func(w http.ResponseWriter, r *http.Request) {
		asked++
		if b, _ := io.ReadAll(r.Body); !strings.Contains(string(b), `"answer":"fine"`) && !strings.Contains(string(b), `"answer":"second"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"answer required"}`))
			return
		}
		_, _ = w.Write([]byte(reply))
	})
	mux.HandleFunc("GET /v1/inbox", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"to_me":[{"id":7,"question":"old and closed","status":"answered","answer":"x"}],"from_me":[]}`))
	})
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
	// what v0.4.1 added: refused in words, and nothing is stored as something else
	if _, err := e.run(t, "reply", "1", "--to-operator"); err == nil || !strings.Contains(err.Error(), "older than this client and cannot mark") {
		t.Fatalf("to-operator: %v", err)
	}
	before := asked
	if _, err := e.run(t, "reply", "1", "fine", "--to-operator"); err == nil || asked != before {
		t.Fatalf("an answer with --to-operator was sent: %v", err)
	}
	if _, err := e.run(t, "announce", "hi", "--initiator", "operator"); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("announce: %v", err)
	}
	mustHave(t, run("inbox"), "cannot list only what is open", "#7")
	mustHave(t, run("inbox", "7"), "old and closed")
	if _, err := e.run(t, "inbox", "8"); err == nil || !strings.Contains(err.Error(), "#8 is not among them") {
		t.Fatalf("inbox 8: %v", err)
	}
	if _, err := e.run(t, "stats"); err == nil || !strings.Contains(err.Error(), "has no stats") {
		t.Fatalf("stats: %v", err)
	}
	if _, err := e.run(t, "versions"); err == nil || !strings.Contains(err.Error(), "older than this client and cannot list versions") {
		t.Fatalf("versions: %v", err)
	}
}
