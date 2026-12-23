package mcp

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/testpg"
)

func TestMCPDecisions(t *testing.T) {
	pool := testpg.Pool(t)
	srv := httptest.NewServer(server.Handler(core.New(pool, core.Config{}), pool.Ping, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/remember" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":5,"stored":true}`))
	}))
	defer old.Close()
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
	t.Setenv("TEAMX_TASK", "main")
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_PRIVATE", "")
	s := &Server{Client: &client.Client{URL: srv.URL, HTTP: srv.Client()}, Cwd: t.TempDir(), Agent: "claude"}
	call := func(name, args string, isErr bool, want ...string) {
		t.Helper()
		r := session(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)[0].Result
		if r.IsError != isErr {
			t.Fatalf("%s %s: %+v", name, args, r)
		}
		if !isErr {
			want = append(want, "<teamx-team-data>") // teammates' texts are framed as data
		}
		for _, w := range want {
			if !strings.Contains(r.Content[0].Text, w) {
				t.Fatalf("%s lacks %q:\n%s", name, w, r.Content[0].Text)
			}
		}
	}
	call("team_remember", `{"text":"banners are cached by the proxy"}`, false, `"stored": true`)
	call("team_remember", `{"text":"banners are cached by the browser"}`, false, `"similar"`, "by the proxy")
	call("team_remember", `{"text":"banners are cached by the browser","supersedes":["1"]}`, false, `"superseded"`)
	call("team_revise", `{"id":2,"action":"edit","text":"banners are cached nowhere","reason":"cache removed"}`, false, `"changed": true`)
	call("team_revise", `{"id":"2","action":"hide","reason":"over"}`, false, `"hidden"`)
	call("team_history", `{"id":2}`, false, "cache removed", "by the browser", `"replaces"`)
	call("team_history", `{}`, false, `"replaced_by": 2`)
	call("team_revise", `{"id":77,"action":"hide","reason":"x"}`, true, "no such decision")
	t.Setenv("TEAMX_PRIVATE", "1")
	call("team_revise", `{"id":2,"action":"restore","reason":"x"}`, true, "private")
	call("team_history", `{"id":2}`, false, `"hidden"`)
	t.Setenv("TEAMX_PRIVATE", "")
	s.Client = &client.Client{URL: old.URL, HTTP: old.Client()}
	call("team_remember", `{"text":"x is y","supersedes":[1]}`, false, "older than this client")
	call("team_revise", `{"id":2,"action":"hide","reason":"x"}`, true, "older than this client")
	call("team_history", `{}`, true, "older than this client")
}
