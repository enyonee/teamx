package core_test

import (
	"encoding/json"
	"hash/fnv"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
)

// Two keys of one person (the same git name on the same host) become one person: data moves
// to the most recently seen key, questions to either key reach the person, and either key
// may answer them.
func TestMergeKeysOfOnePerson(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	home := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "a-laptop", Agent: "claude"}
	work := api.Actor{Name: "Alice", Email: "alice@work.com", Host: "a-desktop", Agent: "codex"}
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.SessionStart, "w1", work, nil)
	ev(t, s, api.Prompt, "w1", work, func(e *api.Event) { e.Text = "work goal" })
	touch(t, s, "w1", work, "main", "w.go")
	if _, err := s.Remember(ctx, api.RememberRequest{Actor: work, Repo: repo, Text: "Decision: keep the work key data"}); err != nil {
		t.Fatal(err)
	}
	q, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice@work.com", Question: "what changed in w.go?"})
	if err != nil {
		t.Fatal(err)
	}
	ev(t, s, api.SessionStart, "h1", home, nil)
	ev(t, s, api.Prompt, "h1", home, func(e *api.Event) { e.Text = "home goal" }) // home is seen last
	// the work key starts a session on the laptop: same name, same host -> merged into home
	work.Host = "a-laptop"
	ev(t, s, api.SessionStart, "w2", work, nil)

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE user_key='alice@work.com'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sessions left on the alias: %d %v", n, err)
	}
	var to, alias string
	if err := pool.QueryRow(ctx, `SELECT to_user FROM inbox WHERE id=$1`, q.QuestionID).Scan(&to); err != nil || to != "alice@example.com" {
		t.Fatalf("question not moved: %q %v", to, err)
	}
	if err := pool.QueryRow(ctx, `SELECT alias_of FROM people WHERE user_key='alice@work.com'`).Scan(&alias); err != nil || alias != "alice@example.com" {
		t.Fatalf("alias: %q %v", alias, err)
	}
	people, _ := s.People(ctx)
	alices := 0
	for _, p := range people {
		if p.Name == "Alice" {
			alices++
		}
	}
	if alices != 1 {
		t.Fatalf("people: %+v", people)
	}
	// a question to the alias key goes to the person
	q2, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice@work.com", Question: "and the tests?"})
	if err != nil || q2.ToUser != "alice@example.com" {
		t.Fatalf("ask alias: %+v %v", q2, err)
	}
	box, err := s.Inbox(ctx, "alice@work.com")
	if err != nil || len(box["to_me"]) != 2 {
		t.Fatalf("inbox by alias: %+v %v", box, err)
	}
	// the alias key answers a question, the primary key the other
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: work, QuestionID: q.QuestionID, Answer: "w.go: a fix"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: home, QuestionID: q2.QuestionID, Answer: "green"}); err != nil {
		t.Fatal(err)
	}
	// a question stored under the alias key (a request that raced the merge) is answered by the primary
	var q3 int64
	if err := pool.QueryRow(ctx, `INSERT INTO inbox(from_user,to_user,question,question_hash,expires_at)
		VALUES ('bob@example.com','alice@work.com','late?','h',now()+interval '1 h') RETURNING id`).Scan(&q3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: home, QuestionID: q3, Answer: "yes"}); err != nil {
		t.Fatalf("reply to the alias key: %v", err)
	}
	// the sessions of both keys are one person's: no overlap between them, one for Bob
	touch(t, s, "h1", home, "main", "w.go")
	if r, err := s.Precheck(ctx, api.PrecheckRequest{Session: "w2", UserKey: "alice@work.com", Repo: repo, Paths: []string{"w.go"}}); err != nil || len(r.Conflicts) != 0 {
		t.Fatalf("own sessions conflict: %+v %v", r, err)
	}
	r, err := s.Precheck(ctx, api.PrecheckRequest{Session: "b1", UserKey: bob.Key(), Repo: repo, Paths: []string{"./w.go", "x.go"}})
	if err != nil || len(r.Conflicts) == 0 || r.Conflicts[0].Path != "w.go" || r.Conflicts[0].User != "Alice" {
		t.Fatalf("precheck: %+v %v", r, err)
	}
	// stragglers under the alias key move on the sweep
	if _, err := pool.Exec(ctx, `UPDATE knowledge SET user_key='alice@work.com'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM knowledge WHERE user_key='alice@work.com'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("knowledge left on the alias: %d %v", n, err)
	}
}

// Precheck lists only live sessions of other people and records nothing.
func TestPrecheck(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	touch(t, s, "a1", alice, "LFS-1", "pkg/a.go", "pkg/b.go")
	ev(t, s, api.SessionStart, "b1", bob, nil)
	r, err := s.Precheck(ctx, api.PrecheckRequest{Session: "b1", UserKey: bob.Key(), Repo: repo, Task: "x", Paths: []string{"pkg/a.go", "pkg/c.go"}})
	if err != nil || len(r.Conflicts) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	c := r.Conflicts[0]
	if c.Path != "pkg/a.go" || c.User != "Alice" || c.Session != "a1" || c.Task != "main" || c.LastTouch == "" {
		t.Fatalf("%+v", c)
	}
	var seen int
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM overlap_seen").Scan(&seen)
	if seen != 0 {
		t.Fatal("precheck claimed overlaps")
	}
	ev(t, s, api.SessionEnd, "a1", alice, nil)
	if r, _ := s.Precheck(ctx, api.PrecheckRequest{Session: "b1", UserKey: bob.Key(), Repo: repo, Paths: []string{"pkg/a.go"}}); len(r.Conflicts) != 0 {
		t.Fatalf("closed session conflicts: %+v", r)
	}
	if _, err := s.Precheck(ctx, api.PrecheckRequest{Repo: repo, Paths: []string{"a"}}); status(err) != http.StatusBadRequest {
		t.Fatalf("no user key: %v", err)
	}
}

// An agent that ended its turn with a question and stays idle waits for its operator.
func TestWaitingForDecision(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "migrate the store" })
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Text = "Done with the schema, see https://x.example/a?b=1.\n\nShould I drop the old table now?"
	})
	if now, _ := s.Now(ctx, repo, ""); now.Sessions[0].Waiting != "" {
		t.Fatalf("waiting too early: %+v", now.Sessions[0])
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET heartbeat_at=heartbeat_at-interval '20 min',
		waiting_since=waiting_since-interval '20 min'`); err != nil {
		t.Fatal(err)
	}
	now, _ := s.Now(ctx, repo, "")
	if !strings.Contains(now.Sessions[0].Waiting, "agent waits for a decision 20 min") || now.Sessions[0].WaitingSince == "" ||
		!now.Sessions[0].Live {
		t.Fatalf("%+v", now.Sessions[0])
	}
	d := ev(t, s, api.SessionStart, "b1", bob, nil).Context
	has(t, "digest", d, "agent waits for a decision 20 min")
	st, _ := s.Standup(ctx, time.Hour, repo, "alice")
	if st.People[0].Sessions[0].Waiting == "" {
		t.Fatalf("standup: %+v", st.People[0].Sessions[0])
	}
	// a closed session waits for nobody and is not live
	_, _ = pool.Exec(ctx, `UPDATE sessions SET status='ended' WHERE id='a1'`)
	for _, c := range mustNow(t, s).Sessions {
		if c.Session == "a1" && (c.Waiting != "" || c.WaitingSince != "" || c.Live) {
			t.Fatalf("closed session still waits: %+v", c)
		}
	}
	_, _ = pool.Exec(ctx, `UPDATE sessions SET status='active' WHERE id='a1'`)
	// the next prompt ends the wait; a turn without a question does not start one
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "yes" })
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) { e.Text = "Dropped it.\n\nAll green." })
	_, _ = pool.Exec(ctx, `UPDATE sessions SET heartbeat_at=heartbeat_at-interval '20 min'`)
	if now, _ := s.Now(ctx, repo, ""); now.Sessions[0].Waiting != "" && now.Sessions[0].Session == "a1" {
		t.Fatalf("still waiting: %+v", now.Sessions)
	}
}

// Scheduled Hermes cron runs stay out of the team view and the digest, make one standup line
// and no feed news; empty sessions are no news either.
func TestCronAndEmptySessions(t *testing.T) {
	s := newSvc(t, core.Config{})
	hermes := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "srv", Agent: "hermes"}
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "hi" })
	for _, id := range []string{"cron1", "cron2"} {
		ev(t, s, api.SessionStart, id, hermes, nil)
		ev(t, s, api.Prompt, id, hermes, func(e *api.Event) {
			e.Text = "[IMPORTANT: You are running as a scheduled cron job. ...]\nCheck the mail"
		})
		ev(t, s, api.TurnEnd, id, hermes, func(e *api.Event) { e.Text = "nothing new in the mail" })
		ev(t, s, api.SessionEnd, id, hermes, nil)
	}
	// an empty session: started and closed, nothing else
	ev(t, s, api.SessionStart, "e1", hermes, nil)
	ev(t, s, api.SessionEnd, "e1", hermes, nil)
	up := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "again" }).Context
	if strings.Contains(up, "Alice") {
		t.Fatalf("cron or empty sessions in the updates: %s", up)
	}
	now, _ := s.Now(ctx, repo, "")
	for _, c := range now.Sessions {
		if strings.HasPrefix(c.Session, "cron") {
			t.Fatalf("cron in now: %+v", c)
		}
	}
	if d := ev(t, s, api.SessionStart, "b2", bob, nil).Context; strings.Contains(d, "Alice") {
		t.Fatalf("cron in the digest: %s", d)
	}
	st, err := s.Standup(ctx, time.Hour, repo, "alice")
	if err != nil || len(st.People) != 1 || len(st.People[0].Sessions) != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	c := st.People[0].Sessions[0]
	if c.Kind != "cron" || c.Runs != 2 || c.Goal != "2 scheduled cron runs" || c.Result != "nothing new in the mail" {
		t.Fatalf("%+v", c)
	}
	// a session with a turn is news when it closes
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "real work" })
	ev(t, s, api.SessionEnd, "a1", alice, nil)
	up = ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "again" }).Context
	has(t, "updates", up, "Alice [session_end]")
}

// fakeEmbedder embeds a text as its bag of words (synonyms folded), so equal word sets are
// equal vectors and texts without common words are orthogonal.
func fakeEmbedder(t *testing.T, calls *atomic.Int32) *httptest.Server {
	syn := map[string]string{"database": "postgres", "db": "postgres"}
	word := regexp.MustCompile(`[\p{L}\p{N}]+`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/embeddings" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "bad", 400)
			return
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		type d struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		}
		var out struct {
			Data []d `json:"data"`
		}
		for i, text := range req.Input {
			v := make([]float64, 1536)
			for _, w := range word.FindAllString(strings.ToLower(text), -1) {
				if s, ok := syn[w]; ok {
					w = s
				}
				h := fnv.New32a()
				h.Write([]byte(w))
				v[h.Sum32()%1536]++
			}
			var n float64
			for _, x := range v {
				n += x * x
			}
			for j := range v {
				v[j] /= math.Max(math.Sqrt(n), 1e-9)
			}
			out.Data = append(out.Data, d{Index: i, Embedding: v})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Embeddings are computed in the background; search fuses meaning with full text; an
// auto-recorded decision that repeats an earlier one in other words is dropped.
func TestSemanticMemory(t *testing.T) {
	var calls atomic.Int32
	srv := fakeEmbedder(t, &calls)
	pool := testpg.Pool(t)
	var have bool
	_ = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema()
		AND table_name='knowledge' AND column_name='embedding')`).Scan(&have)
	if !have {
		t.Skip("pgvector is not installed in the test database")
	}
	s := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: srv.URL, APIKey: "k", SearchDistance: 0.9}})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Text = "Decision: use postgres for the event storage layer\nDecision: deploy the service with helm charts"
	})
	if calls.Load() != 0 {
		t.Fatal("embedding on the hook path")
	}
	if err := s.EmbedPending(ctx); err != nil {
		t.Fatal(err)
	}
	// the same words in another order: not the same text, the same meaning
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Text = "Decision: for the event storage layer use postgres\n```\nDecision: inside code is not a decision\n```"
	})
	var n int
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM knowledge").Scan(&n)
	if n != 3 {
		t.Fatalf("before dedup: %d decisions", n)
	}
	if err := s.EmbedPending(ctx); err != nil {
		t.Fatal(err)
	}
	// the duplicate is marked, not dropped
	var total int
	_ = pool.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE duplicate_of IS NULL) FROM knowledge").Scan(&total, &n)
	if total != 3 || n != 2 {
		t.Fatalf("after dedup: %d decisions, %d not marked", total, n)
	}
	res, err := s.Search(ctx, "storage layer", repo, 10)
	decisions := 0
	for _, h := range res.Hits {
		if h.Kind == "decision" {
			decisions++
		}
	}
	if err != nil || decisions != 1 {
		t.Fatalf("a marked duplicate is searchable: %+v %v", res, err)
	}
	// an explicit team_remember is never dropped by meaning
	if r, err := s.Remember(ctx, api.RememberRequest{Actor: alice, Repo: repo, Text: "postgres for the layer storage event use"}); err != nil || !r.Stored {
		t.Fatal(r, err)
	}
	if err := s.EmbedPending(ctx); err != nil {
		t.Fatal(err)
	}
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM knowledge WHERE duplicate_of IS NULL").Scan(&n)
	if n != 3 {
		t.Fatalf("explicit decision marked: %d", n)
	}
	// "database" is no word of the decision: full text finds nothing, meaning does
	res, err = s.Search(ctx, "database", repo, 5)
	if err != nil || len(res.Hits) == 0 || !strings.Contains(res.Hits[0].Snippet, "postgres") {
		t.Fatalf("semantic search: %+v %v", res, err)
	}
	// without the API full-text search stands alone
	plain := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: "http://127.0.0.1:1", APIKey: "k", Timeout: time.Second}})
	if res, err := plain.Search(ctx, "helm", repo, 5); err != nil || len(res.Hits) != 1 {
		t.Fatalf("fallback: %+v %v", res, err)
	}
	if err := plain.EmbedPending(ctx); err != nil {
		t.Fatalf("nothing pending, no call expected: %v", err)
	}
}

func mustNow(t *testing.T, s *core.Service) api.NowResponse {
	t.Helper()
	now, err := s.Now(ctx, repo, "")
	if err != nil {
		t.Fatal(err)
	}
	return now
}

// Default branches (main, master, production …) are no task: the team view shows none and a
// second session on them is not "already in work".
func TestDefaultBranchesAreNoTask(t *testing.T) {
	s := newSvc(t, core.Config{})
	for _, br := range []string{"LFS-77", "master", "production"} {
		ev(t, s, api.SessionStart, "a-"+br, alice, func(e *api.Event) { e.Task = br })
		ev(t, s, api.Prompt, "a-"+br, alice, func(e *api.Event) { e.Text = "work on " + br })
		d := ev(t, s, api.SessionStart, "b-"+br, bob, func(e *api.Event) { e.Task = br }).Context
		ev(t, s, api.Prompt, "b-"+br, bob, func(e *api.Event) { e.Text = "more on " + br })
		if strings.Contains(d, "already in work") != (br == "LFS-77") {
			t.Fatalf("%s: task in progress line wrong:\n%s", br, d)
		}
	}
	for _, c := range mustNow(t, s).Sessions {
		if c.Task != "" && c.Task != "LFS-77" {
			t.Fatalf("now shows a default branch as a task: %+v", c)
		}
	}
	st, err := s.Standup(ctx, time.Hour, repo, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range st.People {
		if len(p.Tasks) != 1 || p.Tasks[0] != "LFS-77" {
			t.Fatalf("standup tasks: %+v", p.Tasks)
		}
		for _, x := range p.Sessions {
			if x.Task != "" && x.Task != "LFS-77" {
				t.Fatalf("standup session task: %+v", x)
			}
		}
	}
}
