package hook_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/spool"
	"github.com/enyonee/teamx/internal/testpg"
)

func TestPrivateSessionReadsButPublishesNothing(t *testing.T) {
	pool := testpg.Pool(t)
	svc := core.New(pool, core.Config{})
	srv := httptest.NewServer(server.Handler(svc, pool.Ping, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	t.Setenv("TEAMX_TASK", "main")
	t.Setenv("TEAMX", "")
	cwd := t.TempDir()

	as(t, "Alice", "alice@example.com")
	run(t, c, "SessionStart", map[string]any{"session_id": "a1", "cwd": cwd})
	run(t, c, "UserPromptSubmit", map[string]any{"session_id": "a1", "cwd": cwd, "prompt": "Rework the invoice exporter"})

	// Bob's configured private repository: the config file, not the environment
	cfg := filepath.Join(t.TempDir(), "config.json")
	b, _ := json.Marshal(client.Config{PrivateRepos: []string{"github.com/acme/*"}})
	if err := os.WriteFile(cfg, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEAMX_CONFIG", cfg)
	as(t, "Bob", "bob@example.com")
	out, _ := run(t, c, "SessionStart", map[string]any{"session_id": "b1", "cwd": cwd})
	ctx := additional(t, out)
	for _, want := range []string{"private", "Alice", "Rework the invoice exporter", "team_search"} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("private block lacks %q:\n%s", want, ctx)
		}
	}
	if !strings.Contains(out, "private session") || !strings.Contains(out, "systemMessage") {
		t.Fatalf("no notice to the person: %s", out)
	}
	for ev, in := range map[string]map[string]any{
		"UserPromptSubmit": {"session_id": "b1", "cwd": cwd, "prompt": "my secret plan zebra"},
		"Stop":             {"session_id": "b1", "cwd": cwd, "last_assistant_message": "Decision: use zebra storage for everything"},
		"SessionEnd":       {"session_id": "b1", "cwd": cwd, "reason": "other"},
	} {
		if out, _ := run(t, c, ev, in); out != "" {
			t.Fatalf("%s of a private session produced output: %s", ev, out)
		}
	}

	// the server saw nothing of Bob
	now, err := svc.Now(ctx2, "github.com/acme/app", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range now.Sessions {
		if s.UserKey == "bob@example.com" {
			t.Fatalf("private session is in /v1/now: %+v", s)
		}
	}
	if len(now.Sessions) != 1 {
		t.Fatalf("sessions: %+v", now.Sessions)
	}
	people, _ := svc.People(ctx2)
	for _, p := range people {
		if p.Key == "bob@example.com" {
			t.Fatalf("private person registered: %+v", p)
		}
	}
	if hits, _ := svc.Search(ctx2, "zebra", "", 0); len(hits.Hits) != 0 {
		t.Fatalf("private text is searchable: %+v", hits)
	}
	if spool.Pending(spool.Dir()) {
		t.Fatal("private events were queued in the spool")
	}

	// the same repository from a non-private configuration publishes as usual
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	run(t, c, "SessionStart", map[string]any{"session_id": "b2", "cwd": cwd})
	if now, _ = svc.Now(ctx2, "github.com/acme/app", ""); len(now.Sessions) != 2 {
		t.Fatalf("public session missing: %+v", now.Sessions)
	}
}

var ctx2 = context.Background()

// A private session cannot answer teammates, so their questions do not come to it: the block
// does not show them and the session gets no inbox follow hint.
func TestPrivateSessionGetsNoQuestions(t *testing.T) {
	pool := testpg.Pool(t)
	svc := core.New(pool, core.Config{})
	srv := httptest.NewServer(server.Handler(svc, pool.Ping, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	t.Setenv("TEAMX_TASK", "main")
	t.Setenv("TEAMX", "")
	as(t, "Bob", "bob@example.com")
	run(t, c, "SessionStart", map[string]any{"session_id": "b0", "cwd": t.TempDir()}) // Bob is known to the team
	t.Setenv("TEAMX_PRIVATE", "1")
	if _, err := svc.Ask(ctx2, api.AskRequest{Actor: api.Actor{Name: "Alice", Email: "alice@example.com"},
		ToUser: "bob@example.com", Question: "Where does the invoice schema live?"}); err != nil {
		t.Fatal(err)
	}
	out, _ := run(t, c, "SessionStart", map[string]any{"session_id": "b1", "cwd": t.TempDir()})
	ctx := additional(t, out)
	for _, unwanted := range []string{"invoice schema", "alice@example.com", "inbox --follow"} {
		if strings.Contains(ctx, unwanted) {
			t.Fatalf("private block has %q:\n%s", unwanted, ctx)
		}
	}
	if !strings.Contains(ctx, "wait for a non-private session") {
		t.Fatalf("private block does not say where the questions went:\n%s", ctx)
	}
}
