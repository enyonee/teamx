package core_test

import (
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
)

func replyQ(t *testing.T, s *core.Service, r api.ReplyRequest) api.ReplyResponse {
	t.Helper()
	if r.Actor.Name == "" {
		r.Actor = alice
	}
	out, err := s.Reply(ctx, r)
	if err != nil {
		t.Fatalf("reply %+v: %v", r, err)
	}
	return out
}

// Every answer to a question reaches the asking session, each one once; a retry adds nothing.
func TestSeveralAnswers(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	startAt(t, s, "b2", bob, repo, "feat-c")
	id := askQ(t, s, api.AskRequest{Question: "which port?", SessionID: "b1"})
	if r := replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "port one"}); r.Answers != 1 || r.AlreadyAnswered {
		t.Fatalf("first: %+v", r)
	}
	if c := prompt(t, s, "b1", bob).Context; !strings.Contains(c, "port one") {
		t.Fatalf("first answer: %s", c)
	}
	if r := replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "port two"}); r.Answers != 2 || r.AlreadyAnswered {
		t.Fatalf("second: %+v", r)
	}
	if r := replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "port two"}); r.Answers != 2 || !r.AlreadyAnswered {
		t.Fatalf("retry: %+v", r)
	}
	if c := prompt(t, s, "b2", bob).Context; strings.Contains(c, "port two") {
		t.Fatalf("an answer reached a session that did not ask: %s", c)
	}
	if c := prompt(t, s, "b1", bob).Context; !strings.Contains(c, "port two") || strings.Contains(c, "port one") {
		t.Fatalf("second answer: %s", c)
	}
	if c := prompt(t, s, "b1", bob).Context; strings.Contains(c, "port two") {
		t.Fatalf("answer shown twice: %s", c)
	}
	x := inboxOf(t, s, "bob@example.com", "")["from_me"][0]
	if len(x.Answers) != 2 || x.Answers[1].Text != "port two" || x.Answer == nil || *x.Answer != "port one\n\nport two" {
		t.Fatalf("inbox: %+v", x)
	}

	// a question answered before migration 14: its answer stays the first, by an unknown initiator
	old := askQ(t, s, api.AskRequest{Question: "old one?", SessionID: "b1"})
	if _, err := pool.Exec(ctx, `UPDATE inbox SET status='answered', answer='old answer', answered_at=now(), outcome_seen=true WHERE id=$1`, old); err != nil {
		t.Fatal(err)
	}
	replyQ(t, s, api.ReplyRequest{QuestionID: old, Answer: "new answer", Initiator: api.ByAgent})
	if c := prompt(t, s, "b1", bob).Context; !strings.Contains(c, "new answer") || strings.Contains(c, "old answer") {
		t.Fatalf("answer to an old row: %s", c)
	}
	x = inboxOf(t, s, "bob@example.com", "")["from_me"][0]
	if len(x.Answers) != 2 || x.Answers[0].Text != "old answer" || x.Answers[0].Initiator != "" || x.Answers[1].Initiator != api.ByAgent {
		t.Fatalf("old row: %+v", x.Answers)
	}
}

// A message for information is shown once, waits for no answer and leaves its sender no outcome.
func TestFYI(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	out, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "I renamed the config key", SessionID: "b1", Kind: api.KindFYI})
	if err != nil || out.AutoAnswer != "" || !strings.Contains(out.Note, "no answer is expected") {
		t.Fatalf("%+v %v", out, err)
	}
	r := prompt(t, s, "a1", alice)
	if !strings.Contains(r.Context, "For your information") || !strings.Contains(r.Context, "renamed the config key") ||
		strings.Contains(r.Context, "team_reply(question_id=") || !strings.Contains(r.Notice, "for information") {
		t.Fatalf("fyi: %s\n%s", r.Context, r.Notice)
	}
	if c := prompt(t, s, "a1", alice).Context; strings.Contains(c, "renamed") {
		t.Fatalf("shown twice: %s", c)
	}
	// one waiting for a new session is shown at its start
	ev(t, s, api.SessionEnd, "a1", alice, nil)
	askQ(t, s, api.AskRequest{Question: "I moved the tests", SessionID: "b1", Kind: api.KindFYI})
	if c := ev(t, s, api.SessionStart, "a2", alice, nil).Context; !strings.Contains(c, "moved the tests") || strings.Contains(c, "renamed the config key\n") {
		t.Fatalf("start: %s", c)
	}
	if _, err := pool.Exec(ctx, "UPDATE inbox SET expires_at=now()-interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if r := prompt(t, s, "b1", bob); strings.Contains(r.Context, "queued_expired") || strings.Contains(r.Notice, "expired") {
		t.Fatalf("the sender waits for nothing: %s\n%s", r.Context, r.Notice)
	}
}

// An accepted proposal is recorded as one decision; an agent cannot accept a command.
func TestAgreement(t *testing.T) {
	s := newSvc(t, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	id := askQ(t, s, api.AskRequest{Question: "I edit store.go first, you rebase after", Repo: repo, SessionID: "b1", Kind: api.KindAgreement, Initiator: api.ByAgent})
	if c := prompt(t, s, "a1", alice).Context; !strings.Contains(c, "proposal to agree on") || !strings.Contains(c, "agreed=true") {
		t.Fatalf("proposal: %s", c)
	}
	if r := replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "let me look", SessionID: "a1"}); r.Agreed {
		t.Fatalf("%+v", r)
	}
	for i, want := range []bool{true, false} { // the second acceptance is a retry
		r := replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "fine", Agreed: true, SessionID: "a1", Initiator: api.ByAgent})
		if r.Agreed != want {
			t.Fatalf("acceptance %d: %+v", i, r)
		}
	}
	res, err := s.Search(ctx, "rebase", repo, 5)
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Kind != "decision" || !strings.Contains(res.Hits[0].Snippet, "Agreed (Bob, Alice)") {
		t.Fatalf("decision: %+v %v", res, err)
	}
	if r := prompt(t, s, "b1", bob); !strings.Contains(r.Context, "agreed with Alice") || !strings.Contains(r.Notice, "agreed with Alice") {
		t.Fatalf("outcome: %s\n%s", r.Context, r.Notice)
	}

	q := askQ(t, s, api.AskRequest{Question: "which file?", SessionID: "b1"})
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q, Answer: "yes", Agreed: true}); status(err) != http.StatusBadRequest {
		t.Fatalf("agreed on a question: %v", err)
	}
	cmd := askQ(t, s, api.AskRequest{Question: "you run git push --force to main", SessionID: "b1", Kind: api.KindAgreement})
	for _, who := range []string{api.ByAgent, ""} {
		if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: cmd, Answer: "ok", Agreed: true, Initiator: who}); status(err) != http.StatusConflict {
			t.Fatalf("agent %q accepted a command: %v", who, err)
		}
	}
	if x := inboxOf(t, s, "alice@example.com", "")["to_me"][0]; x.Answer != nil || x.Agreed {
		t.Fatalf("a refused acceptance was stored: %+v", x)
	}
}

// An answer after the acceptance is an ordinary one; without agreed it takes the acceptance back:
// the decision leaves the digest, the search and the handoff, and may be accepted again.
func TestAgreementWithdrawn(t *testing.T) {
	s := newSvc(t, core.Config{ThreadLimit: 6})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	id := askQ(t, s, api.AskRequest{Question: "I edit store.go first", Repo: repo, SessionID: "b1", Kind: api.KindAgreement})
	reply := func(text string, agreed bool) api.ReplyResponse {
		t.Helper()
		return replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: text, Agreed: agreed, SessionID: "a1"})
	}
	decisions := func() int {
		t.Helper()
		res, err := s.Search(ctx, "store", repo, 5)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, h := range res.Hits {
			if h.Kind == "decision" {
				n++
			}
		}
		return n
	}
	if r := reply("fine", true); !r.Agreed || decisions() != 1 {
		t.Fatalf("accept: %+v", r)
	}
	if r := prompt(t, s, "b1", bob); !strings.Contains(r.Notice, "🤝") {
		t.Fatalf("accepted: %s", r.Notice)
	}
	// more on the accepted proposal: the agreement stands, the answer is an ordinary one
	if r := reply("I am done by noon", true); r.Agreed || r.Withdrawn || decisions() != 1 {
		t.Fatalf("addition: %+v", r)
	}
	if r := prompt(t, s, "b1", bob); strings.Contains(r.Notice, "🤝") || !strings.Contains(r.Context, "answered \"I edit store.go first\":\n  I am done by noon") {
		t.Fatalf("addition: %s\n%s", r.Notice, r.Context)
	}
	ev(t, s, api.SessionEnd, "a1", alice, nil) // its handoff carries the decision
	if r := reply("no, I need the file now", false); !r.Withdrawn || decisions() != 0 {
		t.Fatalf("withdraw: %+v, %d decisions", r, decisions())
	}
	if h, err := s.Handoffs(ctx, repo, "feat-a"); err != nil || len(h.Handoffs) != 1 || len(h.Handoffs[0].Decisions) != 0 {
		t.Fatalf("handoff: %+v %v", h, err)
	}
	r := prompt(t, s, "b1", bob)
	if strings.Contains(r.Notice, "🤝") || strings.Contains(r.Context, "recorded as a decision") ||
		!strings.Contains(r.Context, "no longer agreed") || !strings.Contains(r.Context, "I need the file now") {
		t.Fatalf("withdrawn: %s\n%s", r.Notice, r.Context)
	}
	if d := ev(t, s, api.SessionStart, "b2", bob, nil).Context; strings.Contains(d, "] Agreed (") {
		t.Fatalf("digest still lists it: %s", d)
	}
	if r := reply("fine", true); !r.Agreed || decisions() != 1 {
		t.Fatalf("accept again: %+v", r)
	}
	// the thread is full now, and the acceptance can still be taken back
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: id, Answer: "more", Agreed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: id, Answer: "and more", Agreed: true}); status(err) != http.StatusConflict {
		t.Fatalf("limit: %v", err)
	}
	if r := reply("no", false); !r.Withdrawn || decisions() != 0 {
		t.Fatalf("withdraw at the limit: %+v", r)
	}
}

// Follow-ups sent at once do not pass the thread limit together.
func TestConcurrentFollowUps(t *testing.T) {
	s := newSvc(t, core.Config{ThreadLimit: 5})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	root := askQ(t, s, api.AskRequest{Question: "root", SessionID: "b1"})
	var ok, limited atomic.Int32
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			_, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: fmt.Sprintf("follow-up %d", i), ParentQuestionID: root})
			switch status(err) {
			case 200:
				ok.Add(1)
			case http.StatusConflict:
				limited.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 4 || limited.Load() != 8 {
		t.Fatalf("stored %d, limited %d", ok.Load(), limited.Load())
	}
}

// A thread of follow-ups and answers stops at the limit; a first answer is always taken.
func TestThreadLimit(t *testing.T) {
	s := newSvc(t, core.Config{ThreadLimit: 4})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	q1 := askQ(t, s, api.AskRequest{Question: "one", SessionID: "b1"})
	replyQ(t, s, api.ReplyRequest{QuestionID: q1, Answer: "1"})
	q2 := askQ(t, s, api.AskRequest{Question: "two", ParentQuestionID: q1, SessionID: "b1"})
	q3 := askQ(t, s, api.AskRequest{Question: "three", ParentQuestionID: q2, SessionID: "b1"})
	limited := func(what string, err error) {
		t.Helper()
		if status(err) != http.StatusConflict || !strings.Contains(err.Error(), "thread_limit") || !strings.Contains(err.Error(), "operator") {
			t.Fatalf("%s: %v", what, err)
		}
	}
	_, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "four", ParentQuestionID: q1})
	limited("follow-up", err)
	// a retry of an open question is a duplicate, not one more message
	if d, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "three", ParentQuestionID: q2}); err != nil || !d.Duplicate || d.QuestionID != q3 {
		t.Fatalf("duplicate at the limit: %+v %v", d, err)
	}
	_, err = s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q1, Answer: "1 again"})
	limited("another answer", err)
	replyQ(t, s, api.ReplyRequest{QuestionID: q3, Answer: "3"})
	askQ(t, s, api.AskRequest{Question: "a new thread", SessionID: "b1"})
}

func TestStats(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	carol := api.Actor{Name: "Carol", Email: "carol@example.com", Host: "c", Agent: "claude"}
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	startAt(t, s, "c1", carol, repo, "feat-c")
	if st, err := s.Stats(ctx, time.Hour, ""); err != nil || st.Messages != 0 || st.MedianAnswerSeconds != nil {
		t.Fatalf("empty: %+v %v", st, err)
	}
	answer := func(started, answered string, secs int) {
		t.Helper()
		id := askQ(t, s, api.AskRequest{Question: fmt.Sprintf("q %d", secs), Initiator: started})
		replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "a", Initiator: answered})
		replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "more", Initiator: api.ByOperator}) // the first answer counts
		if _, err := pool.Exec(ctx, "UPDATE inbox SET answered_at = ts + make_interval(secs => $2) WHERE id=$1", id, secs); err != nil {
			t.Fatal(err)
		}
	}
	answer(api.ByAgent, api.ByAgent, 10)
	answer(api.ByOperator, api.ByAgent, 30)
	answer("", "", 500)
	askQ(t, s, api.AskRequest{Question: "open", Initiator: api.ByAgent})
	askQ(t, s, api.AskRequest{Question: "news", Kind: api.KindFYI, Initiator: api.ByAgent})
	askQ(t, s, api.AskRequest{Actor: carol, Question: "expired"})
	if _, err := pool.Exec(ctx, "UPDATE inbox SET expires_at=now() WHERE question='expired'"); err != nil {
		t.Fatal(err)
	}
	st, err := s.Stats(ctx, time.Hour, "")
	if err != nil || st.Messages != 6 || st.FYI != 1 || st.StartedDeclared != (api.Declared{Agent: 3, Operator: 1, Unknown: 2}) ||
		st.Answered != 3 || st.AnsweredDeclared != (api.Declared{Agent: 2, Unknown: 1}) || st.Autonomous != 1 ||
		st.MedianAnswerSeconds == nil || *st.MedianAnswerSeconds != 30 || st.Unanswered != 2 || st.StillOpen != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	if st, err = s.Stats(ctx, time.Hour, "carol"); err != nil || st.Messages != 1 || st.Unanswered != 1 || st.StillOpen != 0 || st.User != "carol@example.com" {
		t.Fatalf("carol: %+v %v", st, err)
	}
	if _, err := pool.Exec(ctx, "UPDATE inbox SET ts = ts - interval '2 hours'"); err != nil {
		t.Fatal(err)
	}
	if st, err = s.Stats(ctx, time.Hour, ""); err != nil || st.Messages != 0 {
		t.Fatalf("window: %+v %v", st, err)
	}
}

func TestAskRefusesUnknownKindAndInitiator(t *testing.T) {
	s := newSvc(t, core.Config{})
	for _, r := range []api.AskRequest{{Kind: "order"}, {Initiator: "boss"}} {
		r.Actor, r.ToUser, r.Question = bob, "alice", "x"
		if _, err := s.Ask(ctx, r); status(err) != http.StatusBadRequest {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: bob, QuestionID: 1, Answer: "x", Initiator: "boss"}); status(err) != http.StatusBadRequest {
		t.Fatal(err)
	}
}

// The immediate answer finds the teammate's decision by meaning, only theirs, before their
// latest ones; without the embedding API it is what it was.
func TestAskFindsByMeaning(t *testing.T) {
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
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	remember := func(a api.Actor, text string) {
		t.Helper()
		if _, err := s.Remember(ctx, api.RememberRequest{Actor: a, Repo: repo, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	remember(alice, "postgres sixteen holds events")
	remember(bob, "postgres belongs to bob")
	for i := range 4 {
		remember(alice, fmt.Sprintf("unrelated note %d", i))
	}
	if err := s.EmbedPending(ctx); err != nil {
		t.Fatal(err)
	}
	ask := func(s *core.Service, q string) string {
		t.Helper()
		out, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: q, Repo: repo})
		if err != nil {
			t.Fatal(err)
		}
		return out.AutoAnswer
	}
	if a := ask(s, "which database"); !strings.Contains(a, "postgres sixteen") || strings.Contains(a, "belongs to bob") {
		t.Fatalf("by meaning: %s", a)
	}
	before := calls.Load()
	askQ(t, s, api.AskRequest{Question: "database moved", Kind: api.KindFYI})
	if calls.Load() != before {
		t.Fatal("a message for information was embedded")
	}
	broken := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: "http://127.0.0.1:1", APIKey: "k"}})
	if a := ask(broken, "what database"); !strings.Contains(a, "unrelated note 3") {
		t.Fatalf("without the API: %s", a)
	}
}

// Only an agent's own acceptance is told to report in one line without the question blocks.
func TestAgreementReportHint(t *testing.T) {
	s := newSvc(t, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	for who, want := range map[string]bool{api.ByAgent: true, api.ByOperator: false} {
		id := askQ(t, s, api.AskRequest{Question: "who goes first, as " + who, Repo: repo, SessionID: "b1", Kind: api.KindAgreement, Initiator: api.ByAgent})
		r := replyQ(t, s, api.ReplyRequest{QuestionID: id, Answer: "you do", Agreed: true, SessionID: "a1", Initiator: who})
		if !r.Agreed || strings.Contains(r.Note, "Your whole report of it is one line") != want {
			t.Fatalf("%s: %+v", who, r)
		}
	}
}
