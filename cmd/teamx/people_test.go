package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/testpg"
)

type tenv struct {
	srv *httptest.Server
	svc *core.Service
	cwd string
}

func newEnv(t *testing.T) *tenv {
	t.Helper()
	pool := testpg.Pool(t)
	svc := core.New(pool, core.Config{})
	srv := httptest.NewServer(server.Handler(svc, pool.Ping, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(srv.Close)
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	t.Setenv("TEAMX_TASK", "T-7")
	t.Setenv("TEAMX_HOST", "h")
	return &tenv{srv: srv, svc: svc, cwd: t.TempDir()}
}

func (e *tenv) as(t *testing.T, name, email string) {
	t.Helper()
	t.Setenv("TEAMX_USER_NAME", name)
	t.Setenv("TEAMX_USER_EMAIL", email)
}

// run executes a people command as the identity set by as and returns stdout.
func (e *tenv) run(t *testing.T, cmd string, args ...string) (string, error) {
	t.Helper()
	var out, errw bytes.Buffer
	x := &cli{c: &client.Client{URL: e.srv.URL, HTTP: e.srv.Client()}, cwd: e.cwd, out: &out, errw: &errw, now: time.Now}
	err := x.runCmd(context.Background(), cmd, args)
	return out.String(), err
}

func mustHave(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("output lacks %q:\n%s", w, out)
		}
	}
}

func TestPeopleCommands(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "h", Agent: "claude"}
	bob := api.Actor{Name: "Bob", Email: "bob@example.com", Host: "h", Agent: "claude"}
	for _, a := range []api.Actor{alice, bob} {
		if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.SessionStart, SessionID: a.Name + "1", Actor: a,
			Repo: "github.com/acme/app", Task: "T-7"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: "Alice1", Actor: alice,
		Repo: "github.com/acme/app", Task: "T-7", Text: "Move the store to pgx"}); err != nil {
		t.Fatal(err)
	}

	e.as(t, "Bob", "bob@example.com")
	out, err := e.run(t, "now")
	if err != nil {
		t.Fatal(err)
	}
	mustHave(t, out, "Sessions in github.com/acme/app", "Alice (claude)", "task T-7", "goal:   Move the store to pgx", "Bob (claude)")
	out, _ = e.run(t, "now", "--repo", "github.com/none/such")
	mustHave(t, out, "Nobody has been working in github.com/none/such")
	out, _ = e.run(t, "now", "--json", "--all")
	var nr api.NowResponse
	if json.Unmarshal([]byte(out), &nr) != nil || len(nr.Sessions) != 2 {
		t.Fatalf("now --json: %s", out)
	}

	out, err = e.run(t, "remember", "Store layer uses pgx v5", "--kind", "decision")
	if err != nil {
		t.Fatal(err)
	}
	mustHave(t, out, "Recorded decision #1 for github.com/acme/app")
	out, _ = e.run(t, "remember", "store layer uses PGX v5")
	mustHave(t, out, "Already recorded")
	if _, err := e.run(t, "remember", "x", "--kind", "gossip"); err == nil || !strings.Contains(err.Error(), "--kind must be one of") {
		t.Fatalf("bad kind: %v", err)
	}

	// flags may follow the words
	out, err = e.run(t, "ask", "alice", "which", "driver", "does", "the", "store", "use?")
	if err != nil {
		t.Fatal(err)
	}
	mustHave(t, out, "Question #1 sent to alice@example.com", "live session", "From their stored context", "goal: Move the store to pgx")
	out, _ = e.run(t, "ask", "alice", "which driver does the store use?")
	mustHave(t, out, "You already asked this")
	if _, err := e.run(t, "ask", "carol", "hi"); err == nil || !strings.Contains(err.Error(), "unknown teammate") {
		t.Fatalf("unknown teammate: %v", err)
	}
	if _, err := e.run(t, "ask", "alice"); err == nil {
		t.Fatal("ask without a question must fail")
	}

	e.as(t, "Alice", "alice@example.com")
	out, _ = e.run(t, "inbox")
	mustHave(t, out, "Questions for you (1, 1 waiting", "#1 from bob@example.com", "reply: teamx reply 1 <your answer>")
	out, err = e.run(t, "reply", "#1", "pgx", "v5,", "see", "store/db.go")
	if err != nil {
		t.Fatal(err)
	}
	mustHave(t, out, "Answered question #1")
	out, _ = e.run(t, "reply", "1", "pgx v5, see store/db.go")
	mustHave(t, out, "already has this answer")
	if _, err := e.run(t, "reply", "abc", "x"); err == nil {
		t.Fatal("bad id must fail")
	}
	out, _ = e.run(t, "inbox")
	mustHave(t, out, "Questions for you (0, 0 waiting", "teamx inbox --all")
	out, _ = e.run(t, "inbox", "1")
	mustHave(t, out, "your answer: pgx v5, see store/db.go")
	out, _ = e.run(t, "inbox", "--all")
	mustHave(t, out, "your answer: pgx v5, see store/db.go")

	e.as(t, "Bob", "bob@example.com")
	out, _ = e.run(t, "inbox", "--json")
	var in core.InboxView // the answer no session has shown is still open news
	if json.Unmarshal([]byte(out), &in) != nil || len(in.FromMe) != 1 || in.FromMe[0].Status != "answered" {
		t.Fatalf("inbox --json: %s", out)
	}

	out, err = e.run(t, "standup")
	if err != nil {
		t.Fatal(err)
	}
	mustHave(t, out, "Standup for github.com/acme/app, last 24h", "Alice <alice@example.com>", "goal:   Move the store to pgx",
		"decisions (1):", "[decision] Store layer uses pgx v5", "asked (1):", "#1 to Alice", "answer: pgx v5, see store/db.go",
		"answered (1):")
	out, _ = e.run(t, "standup", "--user", "alice", "--since", "7d", "--json")
	var sr api.StandupResponse
	if json.Unmarshal([]byte(out), &sr) != nil || len(sr.People) != 1 || sr.People[0].UserKey != "alice@example.com" {
		t.Fatalf("standup --json: %s", out)
	}
	if _, err := e.run(t, "standup", "--since", "forever"); err == nil || !strings.Contains(err.Error(), "since") {
		t.Fatalf("bad since: %v", err)
	}
}

func TestPeopleServerDown(t *testing.T) {
	var out, errw bytes.Buffer
	x := &cli{c: &client.Client{URL: "http://127.0.0.1:1"}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
	x.c.HTTP = httptest.NewServer(nil).Client()
	err := x.nowCmd([]string{"--all"})
	if err == nil || !strings.Contains(err.Error(), "cannot reach the server") || !strings.Contains(err.Error(), "teamx doctor") {
		t.Fatalf("server down: %v", err)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestWatch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "h", Agent: "claude"}
	repo := "github.com/acme/app"
	if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.SessionStart, SessionID: "A1", Actor: alice, Repo: repo}); err != nil {
		t.Fatal(err)
	}
	out, errw := &syncBuf{}, &syncBuf{}
	x := &cli{c: &client.Client{URL: e.srv.URL, HTTP: e.srv.Client()}, cwd: e.cwd, out: out, errw: errw, now: time.Now}
	wctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- x.watch(wctx, []string{"--interval", "50ms", "--last", "5"}) }()
	waitFor := func(want string) {
		t.Helper()
		for i := 0; i < 300; i++ {
			if strings.Contains(out.String(), want) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("watch never printed %q:\n%s", want, out.String())
	}
	waitFor("Alice started a session")
	waitFor("Watching github.com/acme/app")
	// new events after the start arrive without repeating the old ones
	if _, err := e.svc.Remember(ctx, api.RememberRequest{Actor: alice, Repo: repo, Text: "Ship on Fridays"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: "A1", Actor: alice, Repo: repo, Text: "fix login"}); err != nil {
		t.Fatal(err)
	}
	waitFor("decision")
	waitFor("fix login")
	if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.SessionEnd, SessionID: "A1", Actor: alice, Repo: repo, Reason: "other"}); err != nil {
		t.Fatal(err)
	}
	waitFor("closed a session")
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "started a session") != 1 || !strings.Contains(out.String(), "Stopped.") {
		t.Fatalf("watch output:\n%s", out.String())
	}
}
