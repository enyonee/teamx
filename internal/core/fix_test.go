package core_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/testpg"
)

// Keys with the same git name on a shared host (CI runners, containers, localhost, no host)
// stay apart, and so do keys that have an open question between them.
func TestNoFalseMerge(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	for i, host := range []string{"runner-x1y2", "gitlab-runner", "ci-build-7", "github-actions", "localhost",
		"3f2a9c1b7d4e", "", "ab"} {
		a := api.Actor{Name: "Release Bot", Email: "bot1@example.com", Host: host, Agent: "codex"}
		b := api.Actor{Name: "Release Bot", Email: "bot2@example.com", Host: host, Agent: "codex"}
		sa, sb := "a"+string(rune('0'+i)), "b"+string(rune('0'+i))
		ev(t, s, api.SessionStart, sa, a, nil)
		ev(t, s, api.SessionStart, sb, b, nil)
		var ka, kb string
		if err := pool.QueryRow(ctx, "SELECT (SELECT user_key FROM sessions WHERE id=$1), (SELECT user_key FROM sessions WHERE id=$2)",
			sa, sb).Scan(&ka, &kb); err != nil || ka != "bot1@example.com" || kb != "bot2@example.com" {
			t.Fatalf("host %q merged: %q %q %v", host, ka, kb, err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM people WHERE alias_of IS NOT NULL").Scan(&n); err != nil || n != 0 {
		t.Fatalf("aliases: %d %v", n, err)
	}

	// an open question between two keys on one host: two people
	home := api.Actor{Name: "Sam", Email: "sam@example.com", Host: "s-laptop", Agent: "claude"}
	other := api.Actor{Name: "Sam", Email: "sam@other.com", Host: "o-desktop", Agent: "claude"}
	ev(t, s, api.SessionStart, "h1", home, nil)
	ev(t, s, api.SessionStart, "o1", other, nil)
	if _, err := s.Ask(ctx, api.AskRequest{Actor: other, ToUser: "sam@example.com", Question: "who owns the deploy?"}); err != nil {
		t.Fatal(err)
	}
	other.Host = "s-laptop"
	ev(t, s, api.SessionStart, "o2", other, nil)
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM people WHERE alias_of IS NOT NULL").Scan(&n); err != nil || n != 0 {
		t.Fatalf("merged despite an open question: %d %v", n, err)
	}
}

// teamx_unmerge_person moves the rows of a merged key back and keeps the key apart.
func TestUnmergePerson(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	home := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "a-laptop", Agent: "claude"}
	work := api.Actor{Name: "Alice", Email: "alice@work.com", Host: "a-desktop", Agent: "codex"}
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.SessionStart, "w1", work, nil)
	ev(t, s, api.Prompt, "w1", work, func(e *api.Event) { e.Text = "work goal" })
	touch(t, s, "w1", work, "main", "w.go")
	if _, err := s.Remember(ctx, api.RememberRequest{Actor: work, Repo: repo, Text: "Decision: the work key's decision"}); err != nil {
		t.Fatal(err)
	}
	q, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice@work.com", Question: "status?"})
	if err != nil {
		t.Fatal(err)
	}
	ev(t, s, api.SessionStart, "h1", home, nil)
	ev(t, s, api.Prompt, "h1", home, func(e *api.Event) { e.Text = "home goal" })
	work.Host = "a-laptop"
	ev(t, s, api.SessionStart, "w2", work, nil) // merged into home
	ev(t, s, api.Prompt, "w2", work, func(e *api.Event) { e.Text = "second work goal" })

	count := func(sql string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(`SELECT count(*) FROM sessions WHERE user_key='alice@work.com'`) != 0 {
		t.Fatal("not merged")
	}
	var moved int
	if err := pool.QueryRow(ctx, "SELECT teamx_unmerge_person('alice@work.com')").Scan(&moved); err != nil || moved != 2 {
		t.Fatalf("unmerge: %d %v", moved, err)
	}
	for sql, want := range map[string]int{
		`SELECT count(*) FROM sessions WHERE user_key='alice@work.com'`:                   2,
		`SELECT count(*) FROM sessions WHERE user_key='alice@example.com'`:                1,
		`SELECT count(*) FROM touches WHERE user_key='alice@work.com'`:                    1,
		`SELECT count(*) FROM knowledge WHERE user_key='alice@work.com'`:                  1,
		`SELECT count(*) FROM docs WHERE user_key='alice@work.com' AND source='decision'`: 1,
		`SELECT count(*) FROM people WHERE alias_of IS NOT NULL`:                          0,
	} {
		if n := count(sql); n != want {
			t.Fatalf("%s: %d, want %d", sql, n, want)
		}
	}
	var to string
	if err := pool.QueryRow(ctx, `SELECT to_user FROM inbox WHERE id=$1`, q.QuestionID).Scan(&to); err != nil || to != "alice@work.com" {
		t.Fatalf("question not moved back: %q %v", to, err)
	}
	// the split key is not merged again
	ev(t, s, api.SessionStart, "w3", work, nil)
	ev(t, s, api.SessionStart, "h2", home, nil)
	if count(`SELECT count(*) FROM people WHERE alias_of IS NOT NULL`) != 0 || count(`SELECT count(*) FROM sessions WHERE user_key='alice@work.com'`) != 3 {
		t.Fatal("merged again after unmerge")
	}
}

// The automatic answer of team_ask: at most 3 sources of 300 characters and 1500 in all;
// verbatim transcript chunks only when there is no summary.
func TestAutoAnswerBounds(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	long := strings.Repeat("deploy the billing service through helm and argo ", 60)
	for i := 0; i < 6; i++ {
		if _, err := pool.Exec(ctx, `INSERT INTO docs(user_key,repo,source,ref,text) VALUES ('alice@example.com',$1,'transcript','a1',$2)`,
			repo, long+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wantTranscript bool) api.AskResponse {
		t.Helper()
		r, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice@example.com", Question: "how do we deploy billing?", Repo: repo})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Sources) == 0 || len(r.Sources) > 3 || len([]rune(r.AutoAnswer)) > 1500 {
			t.Fatalf("bounds: %d sources, %d chars", len(r.Sources), len([]rune(r.AutoAnswer)))
		}
		for _, x := range r.Sources {
			if len([]rune(x.Text)) > 300 || (x.Source == "transcript") != wantTranscript {
				t.Fatalf("source %s (%d chars), want transcript %v", x.Source, len([]rune(x.Text)), wantTranscript)
			}
		}
		return r
	}
	_ = check(true)
	if _, err := s.Remember(ctx, api.RememberRequest{Actor: alice, Repo: repo, Text: "Decision: deploy billing with helm " + long}); err != nil {
		t.Fatal(err)
	}
	// another question: the first one is still open and would be answered as a duplicate
	r, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice@example.com", Question: "billing deploy tooling?", Repo: repo})
	if err != nil || len(r.Sources) == 0 || len(r.Sources) > 3 {
		t.Fatalf("%+v %v", r, err)
	}
	for _, x := range r.Sources {
		if x.Source == "transcript" || len([]rune(x.Text)) > 300 {
			t.Fatalf("with a summary: source %s (%d chars)", x.Source, len([]rune(x.Text)))
		}
	}
}

// GET /v1/inbox gives the text of the question with its answer, so an answer can be shown
// together with the question it answers; the server block shows both too.
func TestInboxAnswerCarriesQuestion(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	srv := httptest.NewServer(server.Handler(s, pool.Ping, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	q, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice@example.com", Question: "which flag gates the export?", SessionID: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q.QuestionID, Answer: "EXPORT_V2"}); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(srv.URL + "/v1/inbox?user=bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var in map[string][]core.InboxItem
	if err := json.NewDecoder(resp.Body).Decode(&in); err != nil || len(in["from_me"]) != 1 {
		t.Fatalf("inbox: %+v %v", in, err)
	}
	if it := in["from_me"][0]; it.Question != "which flag gates the export?" || it.Answer == nil || *it.Answer != "EXPORT_V2" {
		t.Fatalf("answer without its question: %+v", it)
	}
	r := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "x" })
	if !strings.Contains(r.Context, `answered "which flag gates the export?"`) || !strings.Contains(r.Context, "EXPORT_V2") ||
		!strings.Contains(r.Context, "ответил(а) на твой вопрос «") {
		t.Fatalf("block: %s", r.Context)
	}
}
