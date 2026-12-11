package core_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
)

// follows marks sessions as following the inbox now (as their follower's poll does).
func follows(t *testing.T, s *core.Service, user string, sids ...string) {
	t.Helper()
	for _, sid := range sids {
		if err := s.FollowTouch(ctx, user, sid); err != nil {
			t.Fatal(err)
		}
	}
}

func prompt(t *testing.T, s *core.Service, sid string, a api.Actor) api.EventResponse {
	t.Helper()
	return ev(t, s, api.Prompt, sid, a, func(e *api.Event) { e.Text = "x" })
}

func targetOf(t *testing.T, s *core.Service, user string, id int64) (target, from string) {
	t.Helper()
	box := inboxOf(t, s, user, "")
	for _, x := range append(box["to_me"], box["from_me"]...) {
		if x.ID == id {
			return x.TargetSession, x.FromSession
		}
	}
	t.Fatalf("question %d not in %s's inbox", id, user)
	return "", ""
}

// A question goes to a session that follows the inbox before any that does not, whatever
// their repositories and tasks; an addressee that does not follow is replaced by one that
// starts following.
func TestQuestionGoesToFollower(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-x")
	startAt(t, s, "a2", alice, otherRepo, "feat-y")
	follows(t, s, "alice@example.com", "a2")
	q1 := askQ(t, s, api.AskRequest{Question: "q1", Repo: repo, Task: "feat-x"})
	if got, _ := targetOf(t, s, "alice@example.com", q1); got != "a2" {
		t.Fatalf("addressee %q, want the follower a2", got)
	}
	// nobody follows: the best fit takes it; then a session starts following and takes it over
	if _, err := pool.Exec(ctx, `UPDATE sessions SET follow_at=NULL`); err != nil {
		t.Fatal(err)
	}
	q2 := askQ(t, s, api.AskRequest{Question: "q2", Repo: repo, Task: "feat-x"})
	if got, _ := targetOf(t, s, "alice@example.com", q2); got != "a1" {
		t.Fatalf("addressee %q, want a1", got)
	}
	wantIDs(t, "a2 follows", inboxOf(t, s, "alice@example.com", "a2")["to_me"], q1, q2)
	// a following addressee stays when another session starts following too
	wantIDs(t, "a1 follows", inboxOf(t, s, "alice@example.com", "a1")["to_me"])
	wantIDs(t, "a2 keeps", inboxOf(t, s, "alice@example.com", "a2")["to_me"], q1, q2)
}

// Production case (b): the recipient has several live sessions on one repository and task and
// none follows the inbox (an old client). The question is addressed to one of them, and the
// teamx block of every live session shows it once until it is answered; a second answer is
// refused as already answered. GET /v1/inbox without a session lists it as before.
func TestQuestionShownInEverySessionWithoutFollower(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	sids := []string{"e1", "e2", "e3", "e4"}
	for _, sid := range sids {
		startAt(t, s, sid, alice, repo, "production")
	}
	startAt(t, s, "b1", bob, "vyacheslav", "")
	q := askQ(t, s, api.AskRequest{Question: "which build is on preprod?", Repo: "vyacheslav"})
	target, _ := targetOf(t, s, "alice@example.com", q)
	if target == "" {
		t.Fatal("no addressee")
	}
	for _, sid := range sids {
		r := prompt(t, s, sid, alice)
		if strings.Count(r.Context, "which build is on preprod?") != 1 || !strings.Contains(r.Notice, "which build") {
			t.Fatalf("%s: context %q notice %q", sid, r.Context, r.Notice)
		}
		if r := prompt(t, s, sid, alice); strings.Contains(r.Context, "which build") || r.Notice != "" {
			t.Fatalf("%s shown twice: %q %q", sid, r.Context, r.Notice)
		}
	}
	// a session that starts later lists it in its digest and does not repeat it on a prompt
	startAt(t, s, "e5", alice, repo, "production")
	if r := prompt(t, s, "e5", alice); strings.Contains(r.Context, "which build") {
		t.Fatalf("e5 repeated the digest: %q", r.Context)
	}
	// the inbox without a session lists it and records no follower
	box := inboxOf(t, s, "alice@example.com", "")
	wantIDs(t, "all", box["to_me"], q)
	var followers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE follow_at IS NOT NULL`).Scan(&followers); err != nil || followers != 0 {
		t.Fatalf("followers %d %v", followers, err)
	}
	if out, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q, Answer: "build 42"}); err != nil || out.AlreadyAnswered {
		t.Fatalf("reply: %+v %v", out, err)
	}
	out, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q, Answer: "build 43"})
	if err != nil || !out.AlreadyAnswered {
		t.Fatalf("second reply: %+v %v", out, err)
	}
	var answer string
	if err := pool.QueryRow(ctx, `SELECT answer FROM inbox WHERE id=$1`, q).Scan(&answer); err != nil || answer != "build 42" {
		t.Fatalf("answer %q %v", answer, err)
	}
	// answered: no session shows it any more
	startAt(t, s, "e6", alice, repo, "production")
	for _, sid := range []string{"e1", "e6"} {
		if r := prompt(t, s, sid, alice); strings.Contains(r.Context, "which build") {
			t.Fatalf("%s shows an answered question: %q", sid, r.Context)
		}
	}
}

// With a follower the fallback is off: a question delivered in one session's block is not shown
// again in the others (the follower wakes its own session).
func TestNoFallbackWithFollower(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	for _, sid := range []string{"e1", "e2", "ef"} {
		startAt(t, s, sid, alice, repo, "production")
	}
	follows(t, s, "alice@example.com", "ef")
	q := askQ(t, s, api.AskRequest{Question: "is the migration done?", Repo: repo})
	if got, _ := targetOf(t, s, "alice@example.com", q); got != "ef" {
		t.Fatalf("addressee %q, want the follower", got)
	}
	if r := prompt(t, s, "e1", alice); !strings.Contains(r.Context, "is the migration done?") {
		t.Fatalf("e1: %q", r.Context)
	}
	if r := prompt(t, s, "e2", alice); strings.Contains(r.Context, "is the migration done?") {
		t.Fatalf("e2 shows it although a session follows: %q", r.Context)
	}
	// the follower goes quiet: the fallback shows it in e2
	if _, err := pool.Exec(ctx, `UPDATE sessions SET follow_at=now()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if r := prompt(t, s, "e2", alice); !strings.Contains(r.Context, "is the migration done?") {
		t.Fatalf("e2 without a follower: %q", r.Context)
	}
}

// Production case (a): the client could not name the asking session, so the server took
// another session of the asker that does not follow the inbox. The answer goes to the asker's
// session that follows; one that follows keeps its answer; an answer already seen in a teamx
// block is not readdressed.
func TestAnswerGoesToFollowerOfAsker(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "production")
	startAt(t, s, "home", bob, "vyacheslav", "")
	startAt(t, s, "work", bob, otherRepo, "fix/lfs-1")
	follows(t, s, "bob@example.com", "work")
	notes := listen(t, s)

	// asked from "home" (not following): the answer is readdressed to "work" at once
	q1 := askQ(t, s, api.AskRequest{Question: "q1", Repo: "vyacheslav", SessionID: "home"})
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q1, Answer: "a1", SessionID: "a1"}); err != nil {
		t.Fatal(err)
	}
	if _, from := targetOf(t, s, "bob@example.com", q1); from != "work" {
		t.Fatalf("answer wakes %q, want work", from)
	}
	waitNote(t, notes, q1, "work")
	wantIDs(t, "work", inboxOf(t, s, "bob@example.com", "work")["from_me"], q1)
	wantIDs(t, "home", inboxOf(t, s, "bob@example.com", "home")["from_me"])
	var sid string
	if err := pool.QueryRow(ctx, `SELECT session_id FROM events WHERE kind='answer'`).Scan(&sid); err != nil || sid != "a1" {
		t.Fatalf("answer event session %q %v", sid, err)
	}

	// the asking session follows: it keeps the answer
	if _, err := pool.Exec(ctx, `UPDATE sessions SET follow_at=now() WHERE user_key='bob@example.com'`); err != nil {
		t.Fatal(err)
	}
	q2 := askQ(t, s, api.AskRequest{Question: "q2", Repo: "vyacheslav", SessionID: "home"})
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q2, Answer: "a2"}); err != nil {
		t.Fatal(err)
	}
	if _, from := targetOf(t, s, "bob@example.com", q2); from != "home" {
		t.Fatalf("answer wakes %q, want home", from)
	}

	// nobody follows when the answer comes: it stays; a follower that starts later takes it,
	// unless a teamx block has shown it already
	if _, err := pool.Exec(ctx, `UPDATE sessions SET follow_at=NULL`); err != nil {
		t.Fatal(err)
	}
	q3 := askQ(t, s, api.AskRequest{Question: "q3", Repo: "vyacheslav", SessionID: "home"})
	q4 := askQ(t, s, api.AskRequest{Question: "q4", Repo: "vyacheslav", SessionID: "home"})
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q3, Answer: "a3"}); err != nil {
		t.Fatal(err)
	}
	if _, from := targetOf(t, s, "bob@example.com", q3); from != "home" {
		t.Fatalf("answer wakes %q, want home", from)
	}
	r := prompt(t, s, "home", bob) // shows the answer to q3
	if !strings.Contains(r.Context, "a3") {
		t.Fatalf("block: %q", r.Context)
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q4, Answer: "a4"}); err != nil {
		t.Fatal(err)
	}
	wantIDs(t, "work follows", inboxOf(t, s, "bob@example.com", "work")["from_me"], q1, q4)
	if _, from := targetOf(t, s, "bob@example.com", q3); from != "home" {
		t.Fatalf("a seen answer moved to %q", from)
	}
}

func listen(t *testing.T, s *core.Service) <-chan core.PushNote {
	t.Helper()
	lctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	ready := make(chan struct{})
	got := make(chan core.PushNote, 100)
	go func() { _ = s.Listen(lctx, func() { close(ready) }, func(n core.PushNote) { got <- n }) }()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("listen: not ready")
	}
	return got
}

// waitNote waits for a notification of question id addressed (answer) to session fs.
func waitNote(t *testing.T, notes <-chan core.PushNote, id int64, fs string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case n := <-notes:
			if n.T == "i" && n.ID == id && n.FromSession == fs {
				return
			}
		case <-deadline:
			t.Fatalf("no notification of #%d for %s", id, fs)
		}
	}
}
