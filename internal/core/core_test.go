package core_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
)

var (
	ctx   = context.Background()
	alice = api.Actor{Name: "Alice", Email: "alice@example.com", Host: "a-laptop", Agent: "claude"}
	bob   = api.Actor{Name: "Bob", Email: "bob@example.com", Host: "b-laptop", Agent: "claude"}
)

const repo = "github.com/acme/app"

func newSvc(t *testing.T, cfg core.Config) *core.Service {
	return core.New(testpg.Pool(t), cfg)
}

// feedUntil polls the feed until done accepts it. The feed lists an event only once every
// older transaction in the Postgres cluster has finished, and other test packages run
// transactions against the same cluster, so a just-committed event may appear a little later.
func feedUntil(t *testing.T, s *core.Service, repo string, done func([]core.FeedItem) bool) []core.FeedItem {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		feed, err := s.Feed(ctx, repo, 0, 500)
		if err != nil {
			t.Fatal(err)
		}
		if done(feed) {
			return feed
		}
		if time.Now().After(deadline) {
			t.Fatalf("feed did not reach the expected state: %+v", feed)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func ev(t *testing.T, s *core.Service, typ, sid string, a api.Actor, f func(*api.Event)) api.EventResponse {
	t.Helper()
	e := api.Event{Type: typ, SessionID: sid, Actor: a, Repo: repo, Task: "main"}
	if f != nil {
		f(&e)
	}
	r, err := s.HandleEvent(ctx, e)
	if err != nil {
		t.Fatalf("%s %s: %v", typ, sid, err)
	}
	return r
}

func status(err error) int {
	if err == nil {
		return 200
	}
	return core.StatusOf(err)
}

func TestFullFlow(t *testing.T) {
	s := newSvc(t, core.Config{})
	d := ev(t, s, api.SessionStart, "a1", alice, nil).Context
	if !strings.Contains(d, "(you are Alice)") || !strings.Contains(d, "- none") {
		t.Fatalf("empty digest: %s", d)
	}
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) {
		e.Text = "Move the store to pgx\nPlan:\n1. schema\n2. queries\n\nthanks"
	})
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Text = "Done with the schema.\nDecision: use pgx v5 for the store layer\nNext: queries."
		e.Transcript = "USER: Move the store to pgx\nASSISTANT: Done with the schema, pgxpool configured."
	})
	ev(t, s, api.SubagentDone, "a1", alice, func(e *api.Event) { e.AgentType = "Explore"; e.Text = "found 3 call sites" })

	up := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "hi" }).Context
	for _, want := range []string{"[teamx] New in " + repo, "Alice [turn] Done with the schema", "[knowledge] [decision]", "Alice [subagent] Explore"} {
		if !strings.Contains(up, want) {
			t.Fatalf("updates lack %q:\n%s", want, up)
		}
	}
	if again := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "again" }).Context; again != "" {
		t.Fatalf("cursor did not advance: %s", again)
	}

	d = ev(t, s, api.SessionStart, "b2", bob, nil).Context
	for _, want := range []string{"Alice (alice@example.com; claude session a1", "goal: Move the store to pgx",
		"plan: 1. schema 2. queries", "latest result: Done with the schema.", "subagent result: Explore: found 3 call sites",
		"Decision: use pgx v5 for the store layer", "team_ask(to_user, question, kind)"} {
		if !strings.Contains(d, want) {
			t.Fatalf("digest lacks %q:\n%s", want, d)
		}
	}

	ask, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "Which driver does the store use?", Repo: repo, SessionID: "b2"})
	if err != nil {
		t.Fatal(err)
	}
	if ask.AnsweredBy != "search" || !strings.Contains(ask.AutoAnswer, "use pgx v5") || !ask.RecipientSessionLive || ask.ToUser != "alice@example.com" {
		t.Fatalf("ask: %+v", ask)
	}
	dup, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "Alice", Question: "which driver does the  store use?", Repo: repo, SessionID: "b2"})
	if err != nil || !dup.Duplicate || dup.QuestionID != ask.QuestionID {
		t.Fatalf("duplicate ask: %+v %v", dup, err)
	}

	in := ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "go on" }).Context
	if !strings.Contains(in, fmt.Sprintf("team_reply(question_id=%d", ask.QuestionID)) || !strings.Contains(in, "Which driver does the store use?") {
		t.Fatalf("question not delivered: %s", in)
	}
	long := "pgx v5 with pgxpool. " + strings.Repeat("Details of the decision follow. ", 40) + "END-OF-ANSWER"
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: bob, QuestionID: ask.QuestionID, Answer: "x"}); status(err) != http.StatusForbidden {
		t.Fatalf("reply by non-addressee: %v", err)
	}
	r, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: ask.QuestionID, Answer: long})
	if err != nil || r.AlreadyAnswered {
		t.Fatal(r, err)
	}
	r, err = s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: ask.QuestionID, Answer: long})
	if err != nil || !r.AlreadyAnswered {
		t.Fatal("a repeated answer must not be added", r, err)
	}
	got := ev(t, s, api.Prompt, "b2", bob, func(e *api.Event) { e.Text = "next" }).Context
	if !strings.Contains(got, "END-OF-ANSWER") || strings.Count(got, "END-OF-ANSWER") != 1 {
		t.Fatalf("live answer missing or truncated (%d chars):\n%s", len(got), got)
	}
	if again := ev(t, s, api.Prompt, "b2", bob, func(e *api.Event) { e.Text = "more" }).Context; strings.Contains(again, "END-OF-ANSWER") {
		t.Fatal("answer delivered twice")
	}

	now, err := s.Now(ctx, repo, "")
	if err != nil || len(now.Sessions) != 3 {
		t.Fatalf("now: %+v %v", now, err)
	}
	ev(t, s, api.SessionEnd, "a1", alice, func(e *api.Event) { e.Reason = "logout" })
	feed := feedUntil(t, s, repo, func(f []core.FeedItem) bool { return len(f) > 0 && f[len(f)-1].Kind == "session_end" })
	if feed[0].Kind != "session_start" {
		t.Fatalf("feed: %+v", feed)
	}
	// the automatic answer: the card and summaries first, at most 3 sources of 300 characters;
	// verbatim transcript chunks only when there is no summary (TestAutoAnswerBounds)
	ask2, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice@example.com", Question: "pgxpool configured?", Repo: repo})
	if err != nil || len(ask2.Sources) == 0 || len(ask2.Sources) > 3 || ask2.Sources[0].Source != "card" {
		t.Fatalf("auto answer: %+v %v", ask2, err)
	}
	for _, x := range ask2.Sources {
		if x.Source == "transcript" || len([]rune(x.Text)) > 300 {
			t.Fatalf("auto answer source: %+v", x)
		}
	}
}

func TestIdempotentEvents(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	ev(t, s, api.SessionStart, "b1", bob, nil)
	e := api.Event{EventID: "e-1", Type: api.SessionStart, SessionID: "a1", Actor: alice, Repo: repo}
	r1, err := s.HandleEvent(ctx, e)
	if err != nil || r1.Duplicate {
		t.Fatal(r1, err)
	}
	r2, err := s.HandleEvent(ctx, e)
	if err != nil || !r2.Duplicate || r2.Context != r1.Context {
		t.Fatalf("replay: %+v %v", r2, err)
	}
	e.Source = "resume"
	if _, err := s.HandleEvent(ctx, e); status(err) != http.StatusConflict {
		t.Fatalf("same id, other content: %v", err)
	}
	// count rows directly: the feed only lists events once every older transaction in the
	// cluster has finished, which other test packages sharing the database may delay
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM events WHERE session_id='a1'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("replayed event was recorded %d times", n)
	}
}

func TestOwnershipAndValidation(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	_, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: "a1", Actor: bob, Text: "x"})
	if status(err) != http.StatusForbidden {
		t.Fatalf("foreign session: %v", err)
	}
	for _, e := range []api.Event{
		{Type: "nope", SessionID: "x", Actor: alice},
		{Type: api.Prompt, Actor: alice},
		{Type: api.Prompt, SessionID: "x"},
	} {
		if _, err := s.HandleEvent(ctx, e); status(err) != http.StatusBadRequest {
			t.Fatalf("%+v: %v", e, err)
		}
	}
	if _, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "nobody", Question: "q"}); status(err) != http.StatusNotFound {
		t.Fatalf("unknown recipient: %v", err)
	}
	if _, err := s.Ask(ctx, api.AskRequest{Actor: alice, ToUser: "alice", Question: "q"}); status(err) != http.StatusBadRequest {
		t.Fatalf("ask yourself: %v", err)
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: 999, Answer: "a"}); status(err) != http.StatusNotFound {
		t.Fatalf("no such question: %v", err)
	}
}

func TestSubagentWithoutTypeIgnored(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	r := ev(t, s, api.SubagentDone, "a1", alice, func(e *api.Event) { e.Text = "suggested prompt" })
	if !r.Ignored {
		t.Fatal("not ignored")
	}
	// count rows directly: an empty feed would also pass while the feed lags (see feedUntil)
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM events").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("ignored event stored %d times", n)
	}
}

func TestLazySessionAndTaskNotification(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "<task-notification>bg job done</task-notification>" })
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "Real goal here" })
	now, _ := s.Now(ctx, repo, "")
	if len(now.Sessions) != 1 || now.Sessions[0].Goal != "Real goal here" || now.Sessions[0].Turns != 2 {
		t.Fatalf("%+v", now)
	}
	// session_end of an unknown session is a no-op
	ev(t, s, api.SessionEnd, "zz", alice, nil)
	// resume returns only what is new, not the full digest
	r := ev(t, s, api.SessionStart, "a1", alice, func(e *api.Event) { e.Source = "resume" })
	if strings.Contains(r.Context, "Teammates' sessions") {
		t.Fatalf("resume got a full digest: %s", r.Context)
	}
}

// Two parallel prompts of the recipient's sessions show a question once between them (only its
// addressee shows it).
func TestParallelSessionsGetQuestionOnce(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "a2", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	if _, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "status of the migration?"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	out := make([]string, 2)
	for i, sid := range []string{"a1", "a2"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: sid, Actor: alice, Repo: repo, Text: "x"})
			if err != nil {
				t.Error(err)
			}
			out[i] = r.Context
		}()
	}
	wg.Wait()
	if n := strings.Count(out[0]+out[1], "status of the migration?"); n != 1 {
		t.Fatalf("question delivered %d times: %q", n, out)
	}
}

func TestQuestionExpiry(t *testing.T) {
	s := newSvc(t, core.Config{QuestionTTL: time.Millisecond})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ask, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "anyone there?", SessionID: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	got := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "x" }).Context
	if !strings.Contains(got, "queued_expired") {
		t.Fatalf("no expiry notice: %s", got)
	}
	if a := ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "x" }).Context; strings.Contains(a, "anyone there?") {
		t.Fatalf("expired question delivered: %s", a)
	}
	// a late answer is still delivered
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: ask.QuestionID, Answer: "late but here"}); err != nil {
		t.Fatal(err)
	}
	if got := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "y" }).Context; !strings.Contains(got, "late but here") {
		t.Fatalf("late answer: %s", got)
	}
	box, err := s.Inbox(ctx, "bob@example.com")
	if err != nil || len(box["from_me"]) != 1 || box["from_me"][0].Status != "answered" {
		t.Fatalf("inbox: %+v %v", box, err)
	}
}

func TestMaxHops(t *testing.T) {
	s := newSvc(t, core.Config{MaxHops: 1})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	q1, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "q one"})
	if err != nil {
		t.Fatal(err)
	}
	q2, err := s.Ask(ctx, api.AskRequest{Actor: alice, ToUser: "bob", Question: "q two", ParentQuestionID: q1.QuestionID})
	if err != nil || q2.Hops != 1 {
		t.Fatal(q2, err)
	}
	_, err = s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "q three", ParentQuestionID: q2.QuestionID})
	if status(err) != http.StatusConflict || !strings.Contains(err.Error(), "max_hops") {
		t.Fatalf("hops: %v", err)
	}
}

func TestRememberAndDecisionEvent(t *testing.T) {
	s := newSvc(t, core.Config{})
	r, err := s.Remember(ctx, api.RememberRequest{Actor: alice, Repo: repo, Kind: "lesson", Text: "Never run migrations by hand"})
	if err != nil || !r.Stored {
		t.Fatal(r, err)
	}
	r, err = s.Remember(ctx, api.RememberRequest{Actor: alice, Repo: repo, Text: "Never run migrations by hand"})
	if err != nil || r.Stored {
		t.Fatal("duplicate stored", r, err)
	}
	ev(t, s, api.Decision, "a1", alice, func(e *api.Event) { e.Kind = "finding"; e.Text = "The cache is never invalidated" })
	d := ev(t, s, api.SessionStart, "b1", bob, nil).Context
	if !strings.Contains(d, "[finding] The cache") && !strings.Contains(d, "The cache is never invalidated") {
		t.Fatalf("decision event not in digest: %s", d)
	}
	if _, err := s.Remember(ctx, api.RememberRequest{Actor: alice, Text: "  "}); status(err) != http.StatusBadRequest {
		t.Fatal(err)
	}
}

func TestDigestBoundKeepsInboxCapped(t *testing.T) {
	s := newSvc(t, core.Config{DigestChars: 500})
	for i := range 5 {
		ev(t, s, api.Prompt, "a"+string(rune('0'+i)), alice, func(e *api.Event) { e.Text = strings.Repeat("long goal ", 30) })
	}
	ev(t, s, api.SessionStart, "b0", bob, nil)
	ev(t, s, api.SessionEnd, "b0", bob, nil) // the question waits for the next session of bob
	long := strings.Repeat("question words ", 60) + "QEND"
	if _, err := s.Ask(ctx, api.AskRequest{Actor: alice, ToUser: "bob", Question: long}); err != nil {
		t.Fatal(err)
	}
	d := ev(t, s, api.SessionStart, "b1", bob, nil).Context
	// the question is cut to its cap and still shown; the full text is one tool call away
	if !strings.Contains(d, "…(truncated)") || !strings.Contains(d, "question words") || strings.Contains(d, "QEND") ||
		!strings.Contains(d, "long texts cut: the team_inbox tool") {
		t.Fatalf("digest bound broke the inbox:\n%s", d)
	}
}

func TestSweepClosesIdleSessions(t *testing.T) {
	s := newSvc(t, core.Config{SessionIdle: time.Millisecond})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "Move the store to pgx" })
	time.Sleep(20 * time.Millisecond)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	now, _ := s.Now(ctx, repo, "")
	if now.Sessions[0].Status != "ended" || now.Sessions[0].Live {
		t.Fatalf("%+v", now.Sessions[0])
	}
	// the next event reactivates it
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "back" })
	if now, _ = s.Now(ctx, repo, ""); now.Sessions[0].Status != "active" {
		t.Fatalf("%+v", now.Sessions[0])
	}
}

// Many long questions and answers must not blow the context: the inbox is capped in count
// and length and counted against the digest bound.
func TestInboxBoundedInContext(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "a0", alice, nil)
	ev(t, s, api.SessionStart, "b0", bob, nil)
	var ids []int64
	for i := range 30 {
		q := fmt.Sprintf("question %d ", i) + strings.Repeat("words ", 1400)
		r, err := s.Ask(ctx, api.AskRequest{Actor: alice, ToUser: "bob", Question: q, SessionID: "a0"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.QuestionID)
	}
	up := ev(t, s, api.Prompt, "b0", bob, func(e *api.Event) { e.Text = "hi" }).Context
	if len(up) > 4200 || !strings.Contains(up, "team_inbox") || !strings.Contains(up, "question 29") {
		t.Fatalf("updates inbox unbounded: %d bytes:\n%.600s", len(up), up)
	}
	// b0 closes; questions asked meanwhile go to the next session, whose digest lists them
	ev(t, s, api.SessionEnd, "b0", bob, nil)
	for i := range 30 {
		q := fmt.Sprintf("later %d ", i) + strings.Repeat("words ", 1400)
		if _, err := s.Ask(ctx, api.AskRequest{Actor: alice, ToUser: "bob", Question: q, SessionID: "a0"}); err != nil {
			t.Fatal(err)
		}
	}
	d := ev(t, s, api.SessionStart, "b1", bob, nil).Context
	if len(d) > 4200 || !strings.Contains(d, "more questions to you") || !strings.Contains(d, "team_inbox") {
		t.Fatalf("digest inbox unbounded: %d bytes:\n%.600s", len(d), d)
	}
	for _, id := range ids[:10] {
		if _, err := s.Reply(ctx, api.ReplyRequest{Actor: bob, QuestionID: id, Answer: strings.Repeat("answer ", 4000)}); err != nil {
			t.Fatal(err)
		}
	}
	up = ev(t, s, api.Prompt, "a0", alice, func(e *api.Event) { e.Text = "hi" }).Context
	if len(up) > 4200 || !strings.Contains(up, "team_inbox") {
		t.Fatalf("outcomes unbounded: %d bytes:\n%.600s", len(up), up)
	}
}

// The operator notice lists an inbox item once: a new session re-lists an open question in its
// digest but does not notify again; parallel sessions of one user get one notice between them.
func TestInboxNoticeOnce(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ask, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "which flag gates the export?", SessionID: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	r := ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "x" })
	if !strings.Contains(r.Notice, "💬 teamx · Bob") || !strings.Contains(r.Notice, "which flag") || strings.Contains(r.Notice, "#") {
		t.Fatalf("notice: %q", r.Notice)
	}
	// the rule comes from the server, so agents of old clients get it too: the number is
	// only for team_reply and is not shown to the operator
	if !strings.Contains(r.Context, "show them to your operator first") ||
		!strings.Contains(r.Context, "do not show the question number to the operator") ||
		!strings.Contains(r.Context, "💬 `teamx · <Name> спрашивает`") || !strings.Contains(r.Context, "🔴 `teamx · <Name> · срочно`") ||
		!strings.Contains(r.Context, "↪ `ответил сам`") || !strings.Contains(r.Context, "```text") ||
		!strings.Contains(r.Context, fmt.Sprintf("team_reply(question_id=%d, answer=...)", ask.QuestionID)) ||
		!strings.Contains(r.Context, "\nteamx rule: show them to your operator first") ||
		strings.Count(r.Context, "do not show the question number") != 1 ||
		strings.Contains(r.Context, fmt.Sprintf("#%d", ask.QuestionID)) {
		t.Fatalf("inbox heading lacks the rule:\n%s", r.Context)
	}
	if r := ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "y" }); r.Notice != "" {
		t.Fatalf("repeated: %q", r.Notice)
	}
	// a1 follows the inbox: the question is not shown again in another session's block
	if _, err := s.InboxFor(ctx, "alice@example.com", "a1"); err != nil {
		t.Fatal(err)
	}
	// another session of alice neither notifies nor lists it: the question went to a1
	r = ev(t, s, api.SessionStart, "a2", alice, nil)
	if r.Notice != "" || strings.Contains(r.Context, "which flag") {
		t.Fatalf("new session: notice %q, context:\n%s", r.Notice, r.Context)
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: ask.QuestionID, Answer: "EXPORT_V2"}); err != nil {
		t.Fatal(err)
	}
	r = ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "z" })
	if !strings.Contains(r.Notice, "✅ teamx · Alice") || !strings.Contains(r.Notice, "answered your question: EXPORT_V2") || strings.Contains(r.Context, fmt.Sprintf("#%d", ask.QuestionID)) {
		t.Fatalf("answer notice: %q", r.Notice)
	}
	if r := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "w" }); r.Notice != "" {
		t.Fatalf("answer repeated: %q", r.Notice)
	}
}

// A session opened and closed with nothing in between (an old conversation resumed just to
// look at it) is not history: it must not be listed, nor take the place of a real session in
// the bounded lists and in the answer to a question.
func TestEmptyClosedSessionsAreNotListed(t *testing.T) {
	s := newSvc(t, core.Config{})
	listed := func() string {
		t.Helper()
		now, err := s.Now(ctx, repo, "")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, x := range now.Sessions {
			ids = append(ids, x.Session)
		}
		return strings.Join(ids, " ")
	}

	ev(t, s, api.SessionStart, "real", alice, nil)
	ev(t, s, api.Prompt, "real", alice, func(e *api.Event) { e.Text = "Move the store to pgx" })
	ev(t, s, api.SessionEnd, "real", alice, nil)
	for i := range 6 { // more than the digest lists
		id := fmt.Sprintf("empty%d", i)
		ev(t, s, api.SessionStart, id, alice, func(e *api.Event) { e.Source = "resume" })
		if got := listed(); got != id+" real" { // open, the person is there
			t.Fatalf("a live session without prompts must be listed, got %q", got)
		}
		ev(t, s, api.SessionEnd, id, alice, nil)
	}
	if got := listed(); got != "real" {
		t.Fatalf("now: %q", got)
	}
	st, err := s.Standup(ctx, time.Hour, repo, "alice")
	if err != nil || len(st.People) != 1 || len(st.People[0].Sessions) != 1 || st.People[0].Sessions[0].Session != "real" {
		t.Fatalf("standup: %+v %v", st, err)
	}
	if d := ev(t, s, api.SessionStart, "b1", bob, nil).Context; !strings.Contains(d, "goal: Move the store to pgx") ||
		strings.Contains(d, "session empty") {
		t.Fatalf("digest:\n%s", d)
	}
	ask, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "what are you doing?", Repo: repo})
	if err != nil || !strings.Contains(ask.AutoAnswer, "goal: Move the store to pgx") {
		t.Fatalf("ask: %+v %v", ask, err)
	}
	ev(t, s, api.SessionEnd, "b1", bob, nil)

	// no prompt was seen (hooks installed mid-session), but the session did something
	for id, f := range map[string]func(*api.Event){
		"edited":    func(e *api.Event) { e.Type = api.Touch; e.Paths = []string{"store.go"} },
		"delegated": func(e *api.Event) { e.Type = api.SubagentDone; e.AgentType = "Explore"; e.Text = "found 3 call sites" },
		"finished":  func(e *api.Event) { e.Type = api.TurnEnd; e.Text = "Done with the schema." },
		"decided":   func(e *api.Event) { e.Type = api.Decision; e.Text = "use pgx v5 for the store layer" },
	} {
		ev(t, s, api.SessionStart, id, bob, nil)
		ev(t, s, "", id, bob, f)
		ev(t, s, api.SessionEnd, id, bob, nil)
		if got := listed(); !strings.Contains(" "+got+" ", " "+id[:min(len(id), 8)]+" ") {
			t.Fatalf("session %q left something behind and must be listed, got %q", id, got)
		}
	}

	// a prompt in a session that was hidden brings it back
	ev(t, s, api.Prompt, "empty0", alice, func(e *api.Event) { e.Text = "back" })
	ev(t, s, api.SessionEnd, "empty0", alice, nil)
	if got := listed(); !strings.HasPrefix(got, "empty0 ") {
		t.Fatalf("resumed and used: %q", got)
	}
}
