package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/api"
)

func TestDecisionCommands(t *testing.T) {
	e := newEnv(t)
	e.as(t, "Alice", "alice@example.com")
	run := func(cmd string, args ...string) string {
		t.Helper()
		out, err := e.run(t, cmd, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	mustHave(t, run("remember", "avatars are stored in the public bucket"), "Recorded decision #1")
	e.as(t, "Bob", "bob@example.com")
	mustHave(t, run("remember", "avatars are stored in the private bucket"), "Recorded decision #2", "Similar decisions", "#1 Alice")
	mustHave(t, run("remember", "avatars are stored in the private bucket", "--supersedes", "#1"), "Already recorded", "Replaced: #1.")
	mustHave(t, run("search", "avatars"), "[decision #2] Bob", "[decision #1] Alice", "[replaced by #2: avatars are stored in the private bucket]")
	mustHave(t, run("decision", "edit", "2", "avatars", "are stored in the media bucket", "--reason", "renamed"), "#2: edit done", "media bucket")
	mustHave(t, run("decision", "hide", "2"), "hide done", "[hidden]")
	mustHave(t, run("remember", "avatars are stored in the media bucket"), "NOT recorded", "restore #2")
	mustHave(t, run("decision", "history"), "#2 hide, Bob", "#1 replaced by #2, Bob")
	mustHave(t, run("decision", "history", "2"), "#2 [hidden]", "replaces #1", "edit, Bob (renamed)", "was: avatars are stored in the private bucket", "now: avatars are stored in the media bucket")
	mustHave(t, run("decision", "restore", "2"), "restore done", "[current]")
	var r api.HistoryResponse
	if err := json.Unmarshal([]byte(run("decision", "history", "1", "--json")), &r); err != nil || r.Decision == nil || r.Decision.ReplacedBy != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	for _, args := range [][]string{{}, {"edit", "2"}, {"hide", "2", "text"}, {"delete", "2"}, {"hide", "x"}, {"hide"}} {
		if _, err := e.run(t, "decision", args...); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	t.Setenv("TEAMX_PRIVATE", "1")
	if _, err := e.run(t, "decision", "hide", "2"); err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("private: %v", err)
	}
	mustHave(t, run("decision", "history", "2"), "[current]")
}

// An older server ignores supersedes and has no /v1/knowledge: the client says so.
func TestDecisionsOldServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/remember", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"id":5,"stored":true}`)) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	e := &tenv{srv: srv, cwd: t.TempDir()}
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	e.as(t, "Bob", "bob@example.com")
	if out, err := e.run(t, "remember", "x is y", "--supersedes", "3"); err != nil || !strings.Contains(out, "Recorded decision #5") || strings.Contains(out, "Replaced") {
		t.Fatalf("%s %v", out, err)
	}
	for _, args := range [][]string{{"hide", "3"}, {"history"}} {
		if _, err := e.run(t, "decision", args...); err == nil || !strings.Contains(err.Error(), "older than this client") {
			t.Fatalf("%v: %v", args, err)
		}
	}
}
