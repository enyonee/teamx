package core_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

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

// prompt sends a message the person typed in session sid.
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

// A question about nothing the recipient's sessions work on goes to the session where they last
// sent a message, whatever the heartbeats and inbox followers of the others; a wake-up notification and
// a scheduled run do not count, and a cron session never takes a question. Only that session's
// block shows it. Without a session the inbox lists everything, as before.
func TestQuestionGoesToLastPrompt(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-x")
	startAt(t, s, "a2", alice, otherRepo, "feat-y")
	startAt(t, s, "acron", alice, repo, "feat-x")
	prompt(t, s, "a1", alice)
	time.Sleep(10 * time.Millisecond)
	prompt(t, s, "a2", alice)
	time.Sleep(10 * time.Millisecond)
	// later: a2's heartbeat, a1's follower and a wake-up of a1 do not move the question to a1
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "<task-notification>done</task-notification>" })
	if err := s.FollowTouch(ctx, "alice@example.com", "a1"); err != nil {
		t.Fatal(err)
	}
	ev(t, s, api.Prompt, "acron", alice, func(e *api.Event) {
		e.Text = "[IMPORTANT: You are running as a scheduled cron job] check"
	})
	q1 := askQ(t, s, api.AskRequest{Question: "q1", Repo: "github.com/acme/third", Task: "feat-x", SessionID: "nobody"})
	if got, _ := targetOf(t, s, "alice@example.com", q1); got != "a2" {
		t.Fatalf("addressee %q, want a2 (the last typed message)", got)
	}
	wantIDs(t, "a1 follower", inboxOf(t, s, "alice@example.com", "a1")["to_me"])
	wantIDs(t, "a2 follower", inboxOf(t, s, "alice@example.com", "a2")["to_me"], q1)
	wantIDs(t, "cron", inboxOf(t, s, "alice@example.com", "acron")["to_me"])
	if r := prompt(t, s, "a1", alice); strings.Contains(r.Context, "q1") {
		t.Fatalf("a1 shows the question of a2: %q", r.Context)
	}
	// a1 now has the latest message, but the question stays with a2, which shows it
	if r := ev(t, s, api.Prompt, "a2", alice, func(e *api.Event) { e.Text = "<task-notification>x</task-notification>" }); !strings.Contains(r.Context, "q1") {
		t.Fatalf("a2 block: %q", r.Context)
	}
	// the next question goes to a1
	q2 := askQ(t, s, api.AskRequest{Question: "q2"})
	if got, _ := targetOf(t, s, "alice@example.com", q2); got != "a1" {
		t.Fatalf("addressee %q, want a1", got)
	}
	// a session start lists only the open questions addressed to it
	r := ev(t, s, api.SessionStart, "a2", alice, func(e *api.Event) { e.Repo, e.Task, e.Source = otherRepo, "feat-y", "resume" })
	if strings.Contains(r.Context, "q2") {
		t.Fatalf("a2 shows a1's question: %q", r.Context)
	}
	// without a session: everything, as for clients before v0.3 and a person's own inbox
	wantIDs(t, "all", inboxOf(t, s, "alice@example.com", "")["to_me"], q1, q2)
	// another person's session is refused
	if _, err := s.InboxFor(ctx, "bob@example.com", "a1"); core.StatusOf(err) != http.StatusForbidden {
		t.Fatalf("foreign session: %v", err)
	}
}

// The addressee closes before the question is delivered: it goes to the open session with the
// next latest message. A delivered question stays where it was shown. With no open session the
// question has no addressee until one opens.
func TestQuestionReaddressedOnClose(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	for _, sid := range []string{"a1", "a2", "a3"} {
		startAt(t, s, sid, alice, repo, "feat-x")
		prompt(t, s, sid, alice)
		time.Sleep(10 * time.Millisecond)
	}
	q1 := askQ(t, s, api.AskRequest{Question: "q1"})
	q2 := askQ(t, s, api.AskRequest{Question: "q2"})
	if got, _ := targetOf(t, s, "alice@example.com", q1); got != "a3" {
		t.Fatalf("addressee %q, want a3", got)
	}
	// a3 shows q1 and q2 (delivered), then a new q3 arrives and a3 closes before showing it
	if r := ev(t, s, api.Prompt, "a3", alice, func(e *api.Event) { e.Text = "<task-notification>x</task-notification>" }); !strings.Contains(r.Context, "q1") {
		t.Fatalf("a3 block: %q", r.Context)
	}
	q3 := askQ(t, s, api.AskRequest{Question: "q3"})
	ev(t, s, api.SessionEnd, "a3", alice, nil)
	if got, _ := targetOf(t, s, "alice@example.com", q3); got != "a2" {
		t.Fatalf("q3 addressee %q, want a2 (the next latest message)", got)
	}
	for _, id := range []int64{q1, q2} {
		if got, _ := targetOf(t, s, "alice@example.com", id); got != "a3" {
			t.Fatalf("delivered #%d moved to %q", id, got)
		}
	}
	wantIDs(t, "a2", inboxOf(t, s, "alice@example.com", "a2")["to_me"], q3)
	// every session closes: a new question has no addressee; the next session to open takes it
	ev(t, s, api.SessionEnd, "a1", alice, nil)
	ev(t, s, api.SessionEnd, "a2", alice, nil)
	q4 := askQ(t, s, api.AskRequest{Question: "q4"})
	if got, _ := targetOf(t, s, "alice@example.com", q4); got != "" {
		t.Fatalf("q4 addressee %q, want none", got)
	}
	if r := ev(t, s, api.SessionStart, "a5", alice, func(e *api.Event) { e.Repo = repo }); !strings.Contains(r.Context, "q4") {
		t.Fatalf("a5 start: %q", r.Context)
	}
	if got, _ := targetOf(t, s, "alice@example.com", q4); got != "a5" {
		t.Fatalf("q4 addressee %q, want a5", got)
	}
}

// An answer reaches only the session that asked: its follower and its teamx block. Another
// session of the asker neither shows it nor is woken, even when it follows the inbox and the
// asking one does not. Asked without a session (an older client) or from a session that has
// closed, the answer reaches no session and stays in the inbox.
func TestAnswerOnlyToAskingSession(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-x")
	startAt(t, s, "home", bob, repo, "feat-x")
	startAt(t, s, "work", bob, repo, "feat-x")
	prompt(t, s, "work", bob)
	if err := s.FollowTouch(ctx, "bob@example.com", "work"); err != nil {
		t.Fatal(err)
	}
	notes := listen(t, s)
	q1 := askQ(t, s, api.AskRequest{Question: "q1", SessionID: "home"})
	qOld := askQ(t, s, api.AskRequest{Question: "q old client"})
	qGone := askQ(t, s, api.AskRequest{Question: "q gone", SessionID: "work"})
	for id, a := range map[int64]string{q1: "a-one", qOld: "a-old", qGone: "a-gone"} {
		if id == qGone {
			ev(t, s, api.SessionEnd, "work", bob, nil)
		}
		if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: id, Answer: a}); err != nil {
			t.Fatal(err)
		}
	}
	waitNote(t, notes, q1, "home")
	if _, from := targetOf(t, s, "bob@example.com", qOld); from != "" {
		t.Fatalf("old client's answer goes to %q", from)
	}
	if _, from := targetOf(t, s, "bob@example.com", qGone); from != "work" {
		t.Fatalf("answer of a closed session moved to %q", from)
	}
	wantIDs(t, "home follower", inboxOf(t, s, "bob@example.com", "home")["from_me"], q1)
	startAt(t, s, "work2", bob, repo, "feat-x")
	wantIDs(t, "work2 follower", inboxOf(t, s, "bob@example.com", "work2")["from_me"])
	r := prompt(t, s, "work2", bob)
	for _, a := range []string{"a-one", "a-old", "a-gone"} {
		if strings.Contains(r.Context, a) {
			t.Fatalf("work2 shows %s: %q", a, r.Context)
		}
	}
	if r := prompt(t, s, "home", bob); !strings.Contains(r.Context, "a-one") || strings.Contains(r.Context, "a-old") ||
		strings.Contains(r.Context, "a-gone") {
		t.Fatalf("home block: %q", r.Context)
	}
	// team_inbox / teamx inbox (no session) list them all
	wantIDs(t, "inbox", inboxOf(t, s, "bob@example.com", "")["from_me"], q1, qOld, qGone)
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

// A follow-up (parent_question_id) belongs to a conversation: it goes to the recipient's session
// that took part in the earlier question, as the asking or the asked one, not to the session
// where they typed last. When that session has closed the usual rule applies.
func TestFollowUpGoesToItsSession(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-x")
	startAt(t, s, "a2", alice, repo, "feat-y")
	startAt(t, s, "b1", bob, repo, "feat-x")
	startAt(t, s, "b2", bob, repo, "feat-y")
	prompt(t, s, "a1", alice)
	prompt(t, s, "b1", bob)
	time.Sleep(10 * time.Millisecond)
	// alice's a1 asks bob (his b1 has the latest message); then both type elsewhere
	q1 := askQ(t, s, api.AskRequest{Actor: alice, ToUser: "bob@example.com", Question: "q1", SessionID: "a1"})
	if got, _ := targetOf(t, s, "bob@example.com", q1); got != "b1" {
		t.Fatalf("q1 addressee %q, want b1", got)
	}
	prompt(t, s, "a2", alice)
	prompt(t, s, "b2", bob)
	time.Sleep(10 * time.Millisecond)
	// bob asks back: the session that asked
	back := askQ(t, s, api.AskRequest{Question: "back", SessionID: "b1", ParentQuestionID: q1})
	if got, _ := targetOf(t, s, "alice@example.com", back); got != "a1" {
		t.Fatalf("ask-back addressee %q, want a1 (it asked q1)", got)
	}
	wantIDs(t, "a1 follower", inboxOf(t, s, "alice@example.com", "a1")["to_me"], back)
	wantIDs(t, "a2 follower", inboxOf(t, s, "alice@example.com", "a2")["to_me"])
	// alice follows up on her own question: the session that got it
	more := askQ(t, s, api.AskRequest{Actor: alice, ToUser: "bob@example.com", Question: "more", SessionID: "a1", ParentQuestionID: q1})
	if got, _ := targetOf(t, s, "bob@example.com", more); got != "b1" {
		t.Fatalf("follow-up addressee %q, want b1 (it got q1)", got)
	}
	// a question without a parent still goes to the latest message
	if got, _ := targetOf(t, s, "alice@example.com", askQ(t, s, api.AskRequest{Question: "new"})); got != "a2" {
		t.Fatalf("new question addressee %q, want a2", got)
	}
	// the session of the conversation has closed
	ev(t, s, api.SessionEnd, "a1", alice, nil)
	late := askQ(t, s, api.AskRequest{Question: "late", SessionID: "b1", ParentQuestionID: q1})
	if got, _ := targetOf(t, s, "alice@example.com", late); got != "a2" {
		t.Fatalf("addressee after close %q, want a2", got)
	}
}
