package core_test

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
)

// Writers are not serialised: these tests drive the invariants that row locks, unique keys
// and the transaction-ordered cursor must keep under real concurrency.

func TestQuotedDecisionKeepsAuthor(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Text = "Done.\nDecision: use pgx v5 for the store layer"
	})
	// Bob's session quotes Alice's decision (other formatting, same normalised text)
	ev(t, s, api.TurnEnd, "b1", bob, func(e *api.Event) {
		e.Text = "Alice wrote:\n> **Decision:** Use `pgx v5` for the store layer\nI agree."
	})
	r, err := s.Remember(ctx, api.RememberRequest{Actor: bob, Repo: repo, Text: "use pgx v5 for the store layer"})
	if err != nil || r.Stored {
		t.Fatalf("explicit duplicate by another user stored: %+v %v", r, err)
	}
	rows, err := pool.Query(ctx, "SELECT user_key FROM knowledge WHERE repo=$1", repo)
	if err != nil {
		t.Fatal(err)
	}
	var authors []string
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		authors = append(authors, k)
	}
	if len(authors) != 1 || authors[0] != alice.Key() {
		t.Fatalf("want one decision by alice, got %v", authors)
	}
	// the same decision in another repository is a different decision
	ev(t, s, api.TurnEnd, "b2", bob, func(e *api.Event) {
		e.Repo = "github.com/acme/other"
		e.Text = "Decision: use pgx v5 for the store layer"
	})
	var n int
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM knowledge").Scan(&n)
	if n != 2 {
		t.Fatalf("decisions: %d, want 2", n)
	}
}

func TestConcurrentDecisionRecordedOnce(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	var wg sync.WaitGroup
	for i, a := range []api.Actor{alice, bob, alice, bob, alice, bob} {
		wg.Go(func() {
			_, err := s.HandleEvent(ctx, api.Event{Type: api.TurnEnd, SessionID: fmt.Sprintf("s%d", i), Actor: a, Repo: repo,
				Text: "Decision: deploy only from the release branch"})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var n int
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM knowledge").Scan(&n)
	if n != 1 {
		t.Fatalf("decision recorded %d times", n)
	}
}

func TestConcurrentRetriesOfOneEvent(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	ev(t, s, api.SessionStart, "b1", bob, nil)
	e := api.Event{EventID: "same", Type: api.SessionStart, SessionID: "a1", Actor: alice, Repo: repo}
	const n = 16
	resps := make([]api.EventResponse, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			r, err := s.HandleEvent(ctx, e)
			if err != nil {
				t.Error(err)
			}
			resps[i] = r
		})
	}
	wg.Wait()
	fresh := 0
	for _, r := range resps {
		if !r.Duplicate {
			fresh++
		}
		if r.Context != resps[0].Context || r.Context == "" {
			t.Fatalf("replayed responses differ: %q vs %q", r.Context, resps[0].Context)
		}
	}
	var events int
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM events WHERE session_id='a1'").Scan(&events)
	if fresh != 1 || events != 1 {
		t.Fatalf("fresh responses %d, events %d; want 1 and 1", fresh, events)
	}
}

// Concurrent answers to one question are all stored, each once, up to the thread limit.
func TestConcurrentReplies(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	q, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "which port does the API use?"})
	if err != nil {
		t.Fatal(err)
	}
	const n = 12
	var stored, limited atomic.Int32
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			r, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: q.QuestionID, Answer: fmt.Sprintf("port %d", 8000+i)})
			switch {
			case err == nil && !r.AlreadyAnswered:
				stored.Add(1)
			case core.StatusOf(err) == http.StatusConflict:
				limited.Add(1)
			default:
				t.Error(r, err)
			}
		})
	}
	wg.Wait()
	// the question and nine answers make the ten messages of a thread
	var answers, events int
	_ = pool.QueryRow(ctx, "SELECT jsonb_array_length(answers) FROM inbox WHERE id=$1", q.QuestionID).Scan(&answers)
	_ = pool.QueryRow(ctx, "SELECT count(*) FROM events WHERE kind='answer'").Scan(&events)
	if stored.Load() != 9 || limited.Load() != 3 || answers != 9 || events != 9 {
		t.Fatalf("stored %d, limited %d, answers %d, events %d", stored.Load(), limited.Load(), answers, events)
	}
}

func TestConcurrentAsksOfOneQuestion(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ids := make([]int64, 10)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			r, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "Is the  release frozen?"})
			if err != nil {
				t.Error(err)
			}
			ids[i] = r.QuestionID
		})
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] || id == 0 {
			t.Fatalf("one question expected, got ids %v", ids)
		}
	}
}

var omittedRx = regexp.MustCompile(`\((\d+) earlier items omitted`)

// Many writers commit while a reader's prompts run concurrently; every event must reach the
// reader exactly once.
func TestCursorDeliversConcurrentWritesExactlyOnce(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "b1", bob, nil)
	const writers, perWriter = 8, 15
	var mu sync.Mutex
	seen := map[string]int{}
	omitted := 0
	collect := func(c string) {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range omittedRx.FindAllStringSubmatch(c, -1) {
			k, _ := strconv.Atoi(m[1])
			omitted += k
		}
		for _, line := range strings.Split(c, "\n") {
			if i := strings.Index(line, "item-"); i >= 0 && strings.Contains(line, "[turn]") {
				seen[strings.Fields(line[i:])[0]]++
			}
		}
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	reader := make(chan struct{})
	go func() {
		defer close(reader)
		for {
			select {
			case <-done:
				return
			default:
			}
			r, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: "b1", Actor: bob, Repo: repo, Text: "go on"})
			if err != nil {
				t.Error(err)
				return
			}
			collect(r.Context)
		}
	}()
	for w := range writers {
		wg.Go(func() {
			a := api.Actor{Name: fmt.Sprintf("W%d", w), Email: fmt.Sprintf("w%d@example.com", w)}
			for j := range perWriter {
				_, err := s.HandleEvent(ctx, api.Event{Type: api.TurnEnd, SessionID: fmt.Sprintf("w%d", w), Actor: a,
					Repo: repo, Text: fmt.Sprintf("item-%d-%d done", w, j)})
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	close(done)
	<-reader
	r := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "final" })
	collect(r.Context)
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("%s delivered %d times", k, n)
		}
	}
	if got := len(seen) + omitted; got != writers*perWriter {
		t.Fatalf("delivered %d (listed %d + omitted %d), want %d", got, len(seen), omitted, writers*perWriter)
	}
}

// The feed holds back events while an older transaction anywhere in the cluster is still
// running, then lists them once it finishes; nothing is lost.
func TestFeedWaitsForOlderTransactions(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	older, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer older.Rollback(ctx)
	if _, err := older.Exec(ctx, "SELECT pg_current_xact_id()"); err != nil { // assigns an xid
		t.Fatal(err)
	}
	ev(t, s, api.SessionStart, "a1", alice, nil)
	if feed, err := s.Feed(ctx, repo, 0, 100); err != nil || len(feed) != 0 {
		t.Fatalf("feed listed an event while an older transaction runs: %+v %v", feed, err)
	}
	if err := older.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	feed := feedUntil(t, s, repo, func(f []core.FeedItem) bool { return len(f) > 0 })
	if len(feed) != 1 || feed[0].Kind != "session_start" {
		t.Fatalf("feed: %+v", feed)
	}
}
