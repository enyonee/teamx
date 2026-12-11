package core_test

import (
	"net/http"
	"testing"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
)

const otherRepo = "github.com/acme/other"

// startAt starts session sid of a in repo r on task task.
func startAt(t *testing.T, s *core.Service, sid string, a api.Actor, r, task string) {
	t.Helper()
	ev(t, s, api.SessionStart, sid, a, func(e *api.Event) { e.Repo, e.Task = r, task })
}

func ids(xs []core.InboxItem) []int64 {
	var out []int64
	for _, x := range xs {
		out = append(out, x.ID)
	}
	return out
}

func inboxOf(t *testing.T, s *core.Service, user, session string) map[string][]core.InboxItem {
	t.Helper()
	box, err := s.InboxFor(ctx, user, session)
	if err != nil {
		t.Fatalf("inbox %s %s: %v", user, session, err)
	}
	return box
}

func wantIDs(t *testing.T, what string, got []core.InboxItem, want ...int64) {
	t.Helper()
	g := ids(got)
	if len(g) != len(want) {
		t.Fatalf("%s: got %v, want %v", what, g, want)
	}
	seen := map[int64]bool{}
	for _, id := range g {
		seen[id] = true
	}
	for _, id := range want {
		if !seen[id] {
			t.Fatalf("%s: got %v, want %v", what, g, want)
		}
	}
}

func askQ(t *testing.T, s *core.Service, r api.AskRequest) int64 {
	t.Helper()
	if r.Actor.Name == "" {
		r.Actor = bob
	}
	if r.ToUser == "" {
		r.ToUser = "alice@example.com"
	}
	out, err := s.Ask(ctx, r)
	if err != nil || out.Duplicate {
		t.Fatalf("ask %+v: %+v %v", r, out, err)
	}
	return out.QuestionID
}

// A question wakes one session of the recipient: the one on the same repository and task,
// else on the same repository, else the most recently active one; or the one the asker named.
// Without a session the inbox lists everything, as before.
func TestQuestionWakesOneSession(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-x")
	startAt(t, s, "a2", alice, repo, "feat-y")
	startAt(t, s, "a3", alice, otherRepo, "feat-x")
	startAt(t, s, "a4", alice, repo, "main")
	// a3 is the most recently active, then a2, a1, a4; a cron run never takes a question
	if _, err := pool.Exec(ctx, `UPDATE sessions SET heartbeat_at = now() - CASE id
		WHEN 'a3' THEN interval '1 min' WHEN 'a2' THEN interval '2 min' WHEN 'a1' THEN interval '3 min'
		ELSE interval '4 min' END WHERE user_key='alice@example.com'`); err != nil {
		t.Fatal(err)
	}
	startAt(t, s, "acron", alice, repo, "feat-z")
	if _, err := pool.Exec(ctx, `UPDATE sessions SET kind='cron' WHERE id='acron'`); err != nil {
		t.Fatal(err)
	}
	// every session follows the inbox (the polls below would make each a follower in turn)
	if _, err := pool.Exec(ctx, `UPDATE sessions SET follow_at=now() WHERE user_key='alice@example.com'`); err != nil {
		t.Fatal(err)
	}

	sameTask := askQ(t, s, api.AskRequest{Question: "q same task", Repo: repo, Task: "feat-x"})
	sameRepo := askQ(t, s, api.AskRequest{Question: "q same repo", Repo: repo, Task: "feat-z"})
	defaultBranch := askQ(t, s, api.AskRequest{Question: "q on main", Repo: repo, Task: "main"})
	elsewhere := askQ(t, s, api.AskRequest{Question: "q elsewhere", Repo: "github.com/acme/none", Task: "feat-x"})
	named := askQ(t, s, api.AskRequest{Question: "q named", Repo: repo, Task: "feat-y", ToRepo: otherRepo, ToTask: "feat-x"})
	namedTask := askQ(t, s, api.AskRequest{Question: "q named task", Repo: otherRepo, ToTask: "feat-y"})

	wantIDs(t, "a1", inboxOf(t, s, "alice@example.com", "a1")["to_me"], sameTask)
	wantIDs(t, "a2", inboxOf(t, s, "alice@example.com", "a2")["to_me"], sameRepo, defaultBranch, namedTask)
	wantIDs(t, "a3", inboxOf(t, s, "alice@example.com", "a3")["to_me"], elsewhere, named)
	wantIDs(t, "a4", inboxOf(t, s, "alice@example.com", "a4")["to_me"])
	wantIDs(t, "cron", inboxOf(t, s, "alice@example.com", "acron")["to_me"])
	// without a session: everything, as for clients before v0.3 and a person's own inbox
	all := inboxOf(t, s, "alice@example.com", "")
	wantIDs(t, "all", all["to_me"], sameTask, sameRepo, defaultBranch, elsewhere, named, namedTask)
	for _, x := range all["to_me"] {
		if x.TargetSession == "" {
			t.Fatalf("no addressee: %+v", x)
		}
	}
	// another person's session is refused
	if _, err := s.InboxFor(ctx, "bob@example.com", "a1"); core.StatusOf(err) != http.StatusForbidden {
		t.Fatalf("foreign session: %v", err)
	}
}

// The addressee closes or goes quiet: the next poll addresses the question to the best session
// left. With none, the question has no addressee and wakes nobody until a session can take it,
// such as one whose inbox follower polls.
func TestQuestionReaddressed(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-x")
	startAt(t, s, "a2", alice, repo, "feat-y")
	startAt(t, s, "a3", alice, otherRepo, "feat-x")
	q := askQ(t, s, api.AskRequest{Question: "where is the fix?", Repo: repo, Task: "feat-x"})
	wantIDs(t, "a1", inboxOf(t, s, "alice@example.com", "a1")["to_me"], q)

	// a1 closes: the follower of a1 no longer gets it, a2 (same repository) does
	ev(t, s, api.SessionEnd, "a1", alice, nil)
	wantIDs(t, "a1 closed", inboxOf(t, s, "alice@example.com", "a1")["to_me"])
	wantIDs(t, "a2", inboxOf(t, s, "alice@example.com", "a2")["to_me"], q)
	var follow *string
	if err := pool.QueryRow(ctx, `SELECT follow_at::text FROM sessions WHERE id='a1'`).Scan(&follow); err != nil || follow != nil {
		t.Fatalf("a closed session follows: %v %v", follow, err)
	}

	// everyone goes quiet (no heartbeat, no follower): no addressee
	if _, err := pool.Exec(ctx, `UPDATE sessions SET heartbeat_at=now()-interval '1 hour', follow_at=NULL`); err != nil {
		t.Fatal(err)
	}
	all := inboxOf(t, s, "alice@example.com", "")
	if len(all["to_me"]) != 1 || all["to_me"][0].TargetSession != "" {
		t.Fatalf("addressee of a quiet person: %+v", all["to_me"])
	}
	// a3's follower polls: it can take the question now (and a2's quiet session cannot)
	wantIDs(t, "a3 follows", inboxOf(t, s, "alice@example.com", "a3")["to_me"], q)
	if _, err := pool.Exec(ctx, `UPDATE sessions SET heartbeat_at=now() WHERE id='a2'`); err != nil {
		t.Fatal(err)
	}
	// the addressee stays while it can take the question (no second wake-up)
	wantIDs(t, "a2 back", inboxOf(t, s, "alice@example.com", "a2")["to_me"])
	wantIDs(t, "a3 stays", inboxOf(t, s, "alice@example.com", "a3")["to_me"], q)

	// a session closed by Sweep for an idle operator still follows; questions asked while no
	// session can take them, or whose addressee went quiet, go to the first one that can
	if _, err := pool.Exec(ctx, `UPDATE sessions SET status='ended', ended_at=heartbeat_at, follow_at=NULL`); err != nil {
		t.Fatal(err)
	}
	q2 := askQ(t, s, api.AskRequest{Question: "and the tests?", Repo: repo, Task: "feat-x"})
	if box := inboxOf(t, s, "alice@example.com", ""); box["to_me"][0].ID != q2 || box["to_me"][0].TargetSession != "" {
		t.Fatalf("addressee of nobody: %+v", box["to_me"])
	}
	wantIDs(t, "idle a2 follows", inboxOf(t, s, "alice@example.com", "a2")["to_me"], q, q2)
}

// The answer to a question wakes only the session that asked it: the one the client named,
// else the asker's session that best fits the asker's repository and task.
func TestAnswerWakesAskingSession(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-x")
	startAt(t, s, "b1", bob, repo, "feat-x")
	startAt(t, s, "b2", bob, repo, "feat-y")
	q1 := askQ(t, s, api.AskRequest{Question: "from b1", Repo: repo, Task: "feat-x"})
	q2 := askQ(t, s, api.AskRequest{Question: "from b2", Repo: repo, Task: "feat-x", SessionID: "b2"})
	q3 := askQ(t, s, api.AskRequest{Question: "foreign session", Repo: repo, Task: "feat-y", SessionID: "a1"})
	// both asking sessions follow the inbox (else an answer goes to a session that does)
	if _, err := pool.Exec(ctx, `UPDATE sessions SET follow_at=now() WHERE user_key='bob@example.com'`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []int64{q1, q2, q3} {
		if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q, Answer: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	wantIDs(t, "b1", inboxOf(t, s, "bob@example.com", "b1")["from_me"], q1)
	wantIDs(t, "b2", inboxOf(t, s, "bob@example.com", "b2")["from_me"], q2, q3)
	wantIDs(t, "bob", inboxOf(t, s, "bob@example.com", "")["from_me"], q1, q2, q3)
}

// Of two sessions of equal rank the one whose inbox follower polls takes the question, even
// when the other had the later heartbeat: only a follower wakes on it.
func TestQuestionPrefersFollowingSession(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "f1", alice, repo, "feat-x")
	startAt(t, s, "f2", alice, repo, "feat-x")
	if _, err := pool.Exec(ctx, `UPDATE sessions SET heartbeat_at = now() - CASE id
		WHEN 'f1' THEN interval '1 min' ELSE interval '3 min' END,
		follow_at = CASE id WHEN 'f2' THEN now() - interval '10 s' END
		WHERE user_key='alice@example.com'`); err != nil {
		t.Fatal(err)
	}
	id := askQ(t, s, api.AskRequest{Question: "q to the follower", Repo: repo, Task: "feat-x"})
	wantIDs(t, "f2", inboxOf(t, s, "alice@example.com", "f2")["to_me"], id)
	wantIDs(t, "f1", inboxOf(t, s, "alice@example.com", "f1")["to_me"])
}
