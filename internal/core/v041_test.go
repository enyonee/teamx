package core_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// wake is a prompt no person typed: the agent wakes up by itself.
func wake(t *testing.T, s *core.Service, sid string, a api.Actor) api.EventResponse {
	t.Helper()
	return ev(t, s, api.Prompt, sid, a, func(e *api.Event) { e.Text = "<task-notification>x</task-notification>" })
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

func item(t *testing.T, s *core.Service, user string, id int64) core.InboxItem {
	t.Helper()
	v, err := s.InboxItemOf(ctx, user, id)
	if err != nil {
		t.Fatal(err)
	}
	return append(v.ToMe, v.FromMe...)[0]
}

// A question passed to the operator is no answer: the asker sees it once and at once, the
// thread and the stats do not count it, it lives longer, and the answer arrives as usual.
func TestPassedToOperator(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{ThreadLimit: 2})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	startAt(t, s, "b2", bob, repo, "feat-c")
	notes := listen(t, s)
	id := askQ(t, s, api.AskRequest{Question: "may I drop the old column?", SessionID: "b1", Initiator: api.ByAgent})
	waitNote(t, notes, id, "b1")
	pass := func(r api.ReplyRequest) (api.ReplyResponse, error) {
		r.Actor, r.QuestionID, r.ToOperator = alice, id, true
		return s.Reply(ctx, r)
	}
	for _, r := range []api.ReplyRequest{{Answer: "asked them"}, {Agreed: true}} {
		if _, err := pass(r); status(err) != http.StatusBadRequest {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	r, err := pass(api.ReplyRequest{SessionID: "a1", Initiator: api.ByAgent})
	if err != nil || !r.ToOperator || r.Answers != 0 || !strings.Contains(r.Note, "Nothing in it is approved") {
		t.Fatalf("%+v %v", r, err)
	}
	waitNote(t, notes, id, "b1") // the asker's follower hears it
	x := item(t, s, "bob@example.com", id)
	if x.Status != "delivered" || x.Answer != nil || x.ToOperatorAt == nil || time.Until(x.ExpiresAt) < 6*24*time.Hour {
		t.Fatalf("%+v", x)
	}
	if c := prompt(t, s, "b2", bob).Context; strings.Contains(c, "old column") {
		t.Fatalf("shown to a session that did not ask: %s", c)
	}
	if r := prompt(t, s, "b1", bob); !strings.Contains(r.Context, "not an answer yet") || !strings.Contains(r.Notice, "passed your question") {
		t.Fatalf("asker: %s\n%s", r.Context, r.Notice)
	}
	if _, err := pass(api.ReplyRequest{}); err != nil { // a retry
		t.Fatal(err)
	}
	if c := prompt(t, s, "b1", bob).Context; strings.Contains(c, "old column") {
		t.Fatalf("told twice: %s", c)
	}
	if st, err := s.Stats(ctx, time.Hour, ""); err != nil || st.Answered != 0 || st.Unanswered != 1 || st.StillOpen != 1 || st.WithOperator != 1 {
		t.Fatalf("stats: %+v %v", st, err)
	}
	// one message so far: a follow-up still fits into the limit of two
	askQ(t, s, api.AskRequest{Question: "it blocks me", ParentQuestionID: id, SessionID: "b1"})
	replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "not before friday", Initiator: api.ByOperator})
	if c := prompt(t, s, "b1", bob).Context; !strings.Contains(c, "not before friday") {
		t.Fatalf("answer: %s", c)
	}
	if _, err := pass(api.ReplyRequest{}); status(err) != http.StatusConflict {
		t.Fatalf("an answered question passed on: %v", err)
	}

	// passed on after it expired: it opens again
	id = askQ(t, s, api.AskRequest{Question: "late one", SessionID: "b1"})
	exec(t, pool, "UPDATE inbox SET expires_at=now()-interval '1 second' WHERE id=$1", id)
	if c := prompt(t, s, "b1", bob).Context; !strings.Contains(c, "queued_expired") {
		t.Fatalf("expiry: %s", c)
	}
	if _, err := pass(api.ReplyRequest{}); err != nil {
		t.Fatal(err)
	}
	if c := prompt(t, s, "b1", bob).Context; !strings.Contains(c, "not an answer yet") {
		t.Fatalf("reopened: %s", c)
	}
}

// The operator is reminded once of a question without an answer: when they type, in the session
// that showed it, or in the one they use once that has closed.
func TestReminder(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "b1", bob, repo, "feat-b")
	startAt(t, s, "a2", alice, otherRepo, "feat-y")
	startAt(t, s, "a1", alice, repo, "feat-a")
	const head = "the only reminder"
	ask := func(q, kind string) int64 {
		t.Helper()
		id := askQ(t, s, api.AskRequest{Question: q, Repo: repo, SessionID: "b1", Kind: kind})
		if c := wake(t, s, "a1", alice).Context; !strings.Contains(c, q) {
			t.Fatalf("%s not shown: %s", q, c)
		}
		return id
	}
	age := func() {
		exec(t, pool, "UPDATE inbox SET delivered_at=now()-interval '3 hours', handed_at=handed_at-interval '3 hours'")
	}
	q1 := ask("first question", "")
	if c := prompt(t, s, "a1", alice).Context; strings.Contains(c, head) {
		t.Fatalf("too early: %s", c)
	}
	age()
	exec(t, pool, "UPDATE inbox SET handed_at=now()") // the two hours start anew
	if c := prompt(t, s, "a1", alice).Context; strings.Contains(c, head) {
		t.Fatalf("right after it was passed on: %s", c)
	}
	age()
	for _, c := range []string{wake(t, s, "a1", alice).Context, prompt(t, s, "a2", alice).Context} {
		if strings.Contains(c, head) {
			t.Fatalf("not at a request of the person in its session: %s", c)
		}
	}
	r := prompt(t, s, "a1", alice)
	if !strings.Contains(r.Context, head) || !strings.Contains(r.Context, "first question") || !strings.Contains(r.Notice, "still waits for your answer") {
		t.Fatalf("reminder: %s\n%s", r.Context, r.Notice)
	}
	if c := prompt(t, s, "a1", alice).Context; strings.Contains(c, "first question") {
		t.Fatalf("reminded twice: %s", c)
	}
	// neither an answered one nor a message for information
	replyQ(t, s, api.ReplyRequest{QuestionID: ask("answered one", ""), Answer: "yes"})
	ask("for information", api.KindFYI)
	age()
	if c := prompt(t, s, "a1", alice).Context; strings.Contains(c, head) {
		t.Fatalf("nothing to remind of: %s", c)
	}
	// its session has closed: requests in two others at once, one reminder
	startAt(t, s, "a3", alice, otherRepo, "feat-z")
	for i := range 8 {
		ev(t, s, api.SessionStart, "a1", alice, func(e *api.Event) { e.Source = "resume" })
		prompt(t, s, "a1", alice)
		q := fmt.Sprintf("round %d", i)
		ask(q, "")
		age()
		ev(t, s, api.SessionEnd, "a1", alice, nil)
		var n atomic.Int32
		var wg sync.WaitGroup
		for _, sid := range []string{"a2", "a3", "a2", "a3"} {
			wg.Go(func() {
				out, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: sid, Actor: alice, Repo: otherRepo, Text: "go"})
				if err != nil {
					t.Error(err)
				}
				if strings.Contains(out.Context, q) {
					n.Add(1)
				}
			})
		}
		wg.Wait()
		if n.Load() != 1 {
			t.Fatalf("%s: %d reminders", q, n.Load())
		}
	}
	if x := item(t, s, "alice@example.com", q1); x.Status != "delivered" {
		t.Fatalf("%+v", x)
	}
}

// The reminder fits into the block whatever else it holds.
func TestReminderInFullBlock(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	long := strings.Repeat("длинный вопрос ", 60)
	askQ(t, s, api.AskRequest{Question: "OLD " + long})
	wake(t, s, "a1", alice)
	exec(t, pool, "UPDATE inbox SET delivered_at=now()-interval '3 hours'")
	for i := range 8 {
		askQ(t, s, api.AskRequest{Question: fmt.Sprintf("new %d %s", i, long)})
		ev(t, s, api.TurnEnd, "b1", bob, func(e *api.Event) { e.Text = strings.Repeat("итог ", 60) })
	}
	c := prompt(t, s, "a1", alice).Context
	if len(c) > 4200 || !strings.Contains(c, "OLD ") || !strings.Contains(c, "more questions to you") {
		t.Fatalf("%d bytes:\n%s", len(c), c)
	}
}

// The addressee is the open session closest to the topic; without one, the last one used.
func TestQuestionGoesToTopic(t *testing.T) {
	s := newSvc(t, core.Config{})
	goal := func(sid, r, branch, text string) {
		t.Helper()
		startAt(t, s, sid, alice, r, branch)
		ev(t, s, api.Prompt, sid, alice, func(e *api.Event) { e.Text = text })
		time.Sleep(5 * time.Millisecond)
	}
	const third = "github.com/acme/third"
	goal("card", third, "feat/abc-123-title", "x")
	goal("cron", repo, "feat/abc-500-x", "[IMPORTANT: You are running as a scheduled cron job] x")
	goal("private", repo, "feat/abc-600-x", "x")
	ev(t, s, api.SessionEnd, "private", alice, func(e *api.Event) { e.Reason = "private" })
	goal("mr", repo, "main", "review !90001")
	goal("samerepo", repo, "main", "x")
	goal("last", otherRepo, "main", "x")
	startAt(t, s, "b1", bob, repo, "feat/abc-123-other")
	for _, x := range []struct{ q, repo, task, session, want string }{
		{"is ABC-123 done?", otherRepo, "main", "", "card"},
		{"does it build?", otherRepo, "feat/abc-123-mine", "", "card"},                    // the asker's branch
		{"does it work?", otherRepo, "main", "b1", "last"},                                // b1 named no card itself
		{"is ABC-12 done?", otherRepo, "main", "", "last"},                                // not ABC-123
		{"is MR 90001 ready?", repo, "main", "", "mr"},                                    // the same repository
		{"is !90001 ready?", third, "main", "", "card"},                                   // another repository's number
		{"is !9000 ready?", repo, "main", "", "samerepo"},                                 // not !90001
		{"see https://" + repo + "/pull/90001", third, "main", "", "mr"},                  // a link names it
		{"look at feat/abc-123-title please", otherRepo, "main", "", "card"},              // the branch by name
		{"is ABC-500 done?", "github.com/acme/none", "main", "", "last"},                  // a scheduled run takes nothing
		{"is ABC-600 done?", "github.com/acme/none", "main", "", "last"},                  // a session made private neither
		{"anything new?", "github.com/acme/none", "main", "", "last"},                     // no topic
		{"is !90001 for ABC-123?", repo, "feat/abc-123-mine", "", "mr"},                   // equally close: the later prompt
		{"which flag does ABC-123 use? repo only here", repo, "feat/zzz-9-y", "", "card"}, // named before the repository
	} {
		id := askQ(t, s, api.AskRequest{Question: x.q, Repo: x.repo, Task: x.task, SessionID: x.session})
		if got, _ := targetOf(t, s, "alice@example.com", id); got != x.want {
			t.Errorf("%q from %s %s: %q, want %q", x.q, x.repo, x.task, got, x.want)
		}
	}
	// earlier messages: "last" answered about DEF-77, so the next question about it goes there
	id := askQ(t, s, api.AskRequest{Question: "who takes DEF-77?", Repo: "github.com/acme/none"})
	replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "me"})
	goal("newer", otherRepo, "main", "x")
	id = askQ(t, s, api.AskRequest{Question: "is DEF-77 merged?", Repo: repo})
	if got, _ := targetOf(t, s, "alice@example.com", id); got != "last" {
		t.Errorf("earlier messages: %q", got)
	}
	// the addressee closes: the next one by the same rules
	id = askQ(t, s, api.AskRequest{Question: "ABC-123 again", Repo: repo})
	ev(t, s, api.SessionEnd, "card", alice, nil)
	if got, _ := targetOf(t, s, "alice@example.com", id); got != "samerepo" {
		t.Errorf("after close: %q", got)
	}
}

// A sleeping session on the topic hands a question it has not shown over once, with a note; one
// that showed it, follows its inbox or is awake keeps it.
func TestSleepingSessionHandsOver(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "topic", alice, repo, "feat/abc-123-title")
	startAt(t, s, "last", alice, otherRepo, "main")
	prompt(t, s, "last", alice)
	ask := func(q string) int64 {
		t.Helper()
		id := askQ(t, s, api.AskRequest{Question: q + " in ABC-123?"})
		if got, _ := targetOf(t, s, "alice@example.com", id); got != "topic" {
			t.Fatalf("addressee %q", got)
		}
		return id
	}
	age := func(id int64) {
		exec(t, pool, "UPDATE inbox SET ts=ts-interval '16 minutes', routed_at=routed_at-interval '16 minutes' WHERE id=$1", id)
	}
	at := func(id int64, want string) {
		t.Helper()
		if got, _ := targetOf(t, s, "alice@example.com", id); got != want {
			t.Fatalf("#%d is with %q, want %q", id, got, want)
		}
	}
	q1 := ask("one")
	if c := prompt(t, s, "last", alice).Context; strings.Contains(c, "one in") {
		t.Fatalf("too early: %s", c)
	}
	age(q1)
	c := prompt(t, s, "last", alice).Context
	if !strings.Contains(c, "one in") || !strings.Contains(c, "session topic ("+repo+", feat/abc-123-title) is closer to it") {
		t.Fatalf("handed over: %s", c)
	}
	if x := item(t, s, "alice@example.com", q1); x.TopicSession != "topic" || x.TargetSession != "last" {
		t.Fatalf("%+v", x)
	}
	if c := prompt(t, s, "topic", alice).Context; strings.Contains(c, "one in") {
		t.Fatalf("shown in both: %s", c)
	}
	prompt(t, s, "last", alice)
	// shown: stays
	q2 := ask("two")
	wake(t, s, "topic", alice)
	age(q2)
	at(q2, "topic")
	// its follower got it: stays
	q3 := ask("three")
	if _, err := s.InboxFollowed(ctx, "alice@example.com", "topic"); err != nil {
		t.Fatal(err)
	}
	age(q3)
	at(q3, "topic")
	wake(t, s, "topic", alice)
	// it wakes up right now: it shows the question itself
	q4 := ask("four")
	age(q4)
	if c := wake(t, s, "topic", alice).Context; !strings.Contains(c, "four in") {
		t.Fatalf("awake: %s", c)
	}
	at(q4, "topic")
	// one hand-over only: the next one stays with "last" although another session is used now
	q5 := ask("five")
	age(q5)
	at(q5, "last")
	startAt(t, s, "newer", alice, otherRepo, "main")
	prompt(t, s, "newer", alice)
	age(q5)
	at(q5, "last")
}

// selects counts the queries that read a person's earlier messages.
type selects struct{ n atomic.Int32 }

func (c *selects) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "from_session AS sid") {
		c.n.Add(1)
	}
	return ctx
}
func (*selects) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Earlier messages are read to choose an addressee, not on every prompt while a question waits in
// a sleeping session.
func TestPromptReadsNoEarlierMessages(t *testing.T) {
	pool := testpg.Pool(t)
	var c selects
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = &c
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	s := core.New(traced, core.Config{})
	startAt(t, s, "other", alice, otherRepo, "main")
	startAt(t, s, "topic", alice, repo, "feat/abc-123-title")
	prompt(t, s, "topic", alice) // on the topic and the last one used: nowhere to hand over to
	id := askQ(t, s, api.AskRequest{Question: "is ABC-123 done?"})
	if c.n.Load() != 1 {
		t.Fatalf("ask: %d", c.n.Load())
	}
	exec(t, pool, "UPDATE inbox SET ts=ts-interval '16 minutes' WHERE id=$1", id)
	for range 3 {
		wake(t, s, "other", alice)
	}
	if got, _ := targetOf(t, s, "alice@example.com", id); got != "topic" || c.n.Load() != 1 {
		t.Fatalf("with %q, read %d times", got, c.n.Load())
	}
}

// A follower older than v0.4.1 says nothing of what its first read lists: the question goes on.
func TestSilentFollowerHandsOver(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "topic", alice, repo, "feat/abc-123-title")
	startAt(t, s, "last", alice, otherRepo, "main")
	prompt(t, s, "last", alice)
	askQ(t, s, api.AskRequest{Question: "is ABC-123 done?"})
	inboxOf(t, s, "alice@example.com", "topic")
	exec(t, pool, "UPDATE inbox SET ts=ts-interval '16 minutes'")
	if c := prompt(t, s, "last", alice).Context; !strings.Contains(c, "is ABC-123 done?") {
		t.Fatalf("stuck in the sleeping session: %s", c)
	}
}

// The hand-over and the display at the same moment: one session shows the question.
func TestHandOverRace(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{SleepAfter: time.Millisecond})
	startAt(t, s, "topic", alice, repo, "feat/abc-123-title")
	startAt(t, s, "last", alice, otherRepo, "main")
	prompt(t, s, "last", alice)
	moved := 0
	for i := range 40 {
		q := fmt.Sprintf("round %d of ABC-123?", i)
		id := askQ(t, s, api.AskRequest{Question: q})
		time.Sleep(3 * time.Millisecond)
		var shown atomic.Int32
		var wg sync.WaitGroup
		for _, sid := range []string{"topic", "last", "topic", "last"} {
			wg.Go(func() {
				out, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: sid, Actor: alice, Repo: repo, Text: "<task-notification>x</task-notification>"})
				if err != nil {
					t.Error(err)
				}
				if strings.Contains(out.Context, q) {
					shown.Add(1)
				}
			})
		}
		wg.Go(func() { _, _ = s.InboxFor(ctx, "alice@example.com", "last") })
		wg.Wait()
		if shown.Load() != 1 {
			t.Fatalf("%s: shown %d times", q, shown.Load())
		}
		if got, _ := targetOf(t, s, "alice@example.com", id); got == "last" {
			moved++
		}
	}
	t.Logf("moved %d of 40", moved)

	// the narrow window: the question moves on while the first session waits for its row
	id := askQ(t, s, api.AskRequest{Question: "narrow ABC-123?"})
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "UPDATE inbox SET target_session='last' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	go func() {
		out, _ := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: "topic", Actor: alice, Repo: repo, Text: "<task-notification>x</task-notification>"})
		got <- out.Context
	}()
	for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE '%handed_seen%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if c := <-got; strings.Contains(c, "narrow") {
		t.Fatalf("the session it left shows it: %s", c)
	}
	if c := wake(t, s, "last", alice).Context; !strings.Contains(c, "narrow") {
		t.Fatalf("lost: %s", c)
	}
}

// An announcement reaches the team once each; not its author, merged keys, test identities or
// people long gone, and never without the operator's word.
func TestAnnounce(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{AnnounceSkip: []string{"probe@*", "*.invalid"}})
	add := func(name, email string) {
		t.Helper()
		startAt(t, s, "s-"+email, api.Actor{Name: name, Email: email, Host: name + "-laptop"}, repo, "main")
	}
	startAt(t, s, "a1", alice, repo, "main")
	add("Bob", "bob@example.com")
	add("Bob", "bob@home.example.com") // merged with the other key
	add("Carol", "carol@example.com")
	add("Gone", "gone@example.com")
	add("Probe", "probe@example.com")
	add("CI", "x@ci.invalid")
	exec(t, pool, "UPDATE people SET last_seen=now()-interval '31 days' WHERE user_key='gone@example.com'")
	req := api.AnnounceRequest{Actor: alice, Text: "v2 is out", Repo: repo, SessionID: "a1"}
	for _, who := range []string{"", api.ByAgent, "boss"} {
		req.Initiator = who
		if _, err := s.Announce(ctx, req); status(err) != http.StatusForbidden || !strings.Contains(err.Error(), "operator") {
			t.Fatalf("%q: %v", who, err)
		}
	}
	req.Initiator = api.ByOperator
	long := req
	long.Text = strings.Repeat("я", 8001)
	if _, err := s.Announce(ctx, long); status(err) != http.StatusBadRequest {
		t.Fatalf("too long: %v", err)
	}
	for i := range 2 { // the second call is a retry
		out, err := s.Announce(ctx, req)
		var names []string
		for _, p := range out.Recipients {
			names = append(names, p.Name)
			if p.Duplicate != (i == 1) {
				t.Fatalf("call %d: %+v", i, p)
			}
		}
		if err != nil || strings.Join(names, ",") != "Bob,Carol" || len(out.Failed) != 0 {
			t.Fatalf("call %d: %+v %v", i, out, err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM inbox").Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d messages, %v", n, err)
	}
	if c := prompt(t, s, "s-carol@example.com", api.Actor{Name: "Carol", Email: "carol@example.com"}).Context; !strings.Contains(c, "v2 is out") {
		t.Fatalf("carol: %s", c)
	}
}

// A message for information waits 30 days to be shown; shown, the same text may be sent anew.
func TestFYIKept(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "main")
	r := api.AskRequest{Actor: bob, ToUser: "alice", Question: "main is red", Kind: api.KindFYI}
	first := askQ(t, s, r)
	if d := time.Until(item(t, s, "alice@example.com", first).ExpiresAt); d < 29*24*time.Hour {
		t.Fatalf("kept for %s", d)
	}
	exec(t, pool, "UPDATE inbox SET ts=ts-interval '3 days'")
	if d, err := s.Ask(ctx, r); err != nil || !d.Duplicate {
		t.Fatalf("not shown yet: %+v %v", d, err)
	}
	if c := prompt(t, s, "a1", alice).Context; !strings.Contains(c, "main is red") {
		t.Fatalf("after 3 days: %s", c)
	}
	if again := askQ(t, s, r); again == first {
		t.Fatal("not sent again")
	}
}

// The open view: what still waits, cut short, with answers no session has shown.
func TestInboxOpen(t *testing.T) {
	s := newSvc(t, core.Config{})
	startAt(t, s, "a1", alice, repo, "main")
	startAt(t, s, "b1", bob, repo, "main")
	long := askQ(t, s, api.AskRequest{Question: "long " + strings.Repeat("words ", 200), SessionID: "b1"})
	seen := askQ(t, s, api.AskRequest{Question: "seen", SessionID: "b1"})
	replyQ(t, s, api.ReplyRequest{QuestionID: seen, Answer: "yes"})
	prompt(t, s, "b1", bob)
	unseen := askQ(t, s, api.AskRequest{Question: "asked from a terminal"})
	replyQ(t, s, api.ReplyRequest{QuestionID: unseen, Answer: "yes"})
	news := askQ(t, s, api.AskRequest{Question: "news", Kind: api.KindFYI})
	a, err := s.InboxOpen(ctx, "alice@example.com")
	if err != nil || a.View != core.ViewOpen || a.More {
		t.Fatalf("%+v %v", a, err)
	}
	wantIDs(t, "to alice", a.ToMe, news, long)
	if x := a.ToMe[1]; !x.Cut || len(x.Question) > 310 {
		t.Fatalf("not short: %+v", x)
	}
	b, err := s.InboxOpen(ctx, "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	wantIDs(t, "from bob", b.FromMe, unseen, long)
	if x := item(t, s, "bob@example.com", long); x.Cut || len(x.Question) < 1000 {
		t.Fatalf("not in full: %+v", x)
	}
	carol := api.Actor{Name: "Carol", Email: "carol@example.com", Host: "c"}
	startAt(t, s, "c1", carol, repo, "main")
	if _, err := s.InboxItemOf(ctx, "carol@example.com", long); status(err) != http.StatusNotFound {
		t.Fatalf("someone else's message: %v", err)
	}
}
