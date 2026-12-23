package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
	"github.com/jackc/pgx/v5"
)

// A prompt that shows a decision does not wait for a change of it under way: the two would wait
// for each other in a circle.
func TestPromptDoesNotWaitForReplacement(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	old := rememberQ(t, s, alice, "thumbnails are rendered by imgproxy").ID
	done := make(chan error, 1)
	holding(t, pool, "LOCK TABLE knowledge_history IN SHARE MODE", func(_ pgx.Tx, waited func()) {
		go func() {
			_, err := s.Remember(ctx, api.RememberRequest{Actor: alice, Repo: repo, Text: "pictures are resized by a lambda", Supersedes: []int64{old}})
			done <- err
		}()
		waited() // the replacement holds its lock on the decision
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		r, err := s.HandleEvent(pctx, api.Event{Type: api.Prompt, SessionID: "b1", Actor: bob, Repo: repo, Text: "who renders thumbnails, imgproxy?"})
		if err != nil || !strings.Contains(r.Context, fmt.Sprintf("- #%d ", old)) {
			t.Errorf("prompt: %v\n%s", err, r.Context)
		}
	})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The news does not show the record of a decision that was replaced, hidden or edited since, also
// when the reader did it in another session; a change by a teammate is news.
func TestNewsLeaveOutStaleDecisions(t *testing.T) {
	s := newSvc(t, core.Config{})
	carol := api.Actor{Name: "Carol", Email: "carol@example.com", Host: "c"}
	for _, x := range []struct {
		sid string
		a   api.Actor
	}{{"b1", bob}, {"c1", carol}} {
		ev(t, s, api.SessionStart, x.sid, x.a, nil)
	}
	csv := rememberQ(t, s, alice, "exports are written as CSV").ID
	jobs := rememberQ(t, s, alice, "nightly jobs run at two").ID
	limit := rememberQ(t, s, alice, "uploads are limited to ten megabytes").ID
	rememberQ(t, s, alice, "invoices are numbered per year")
	parquet := rememberQ(t, s, bob, "exports are written as Parquet", csv).ID
	reviseQ(t, s, bob, jobs, api.ActionHide, "", "")
	reviseQ(t, s, bob, limit, api.ActionEdit, "uploads are limited to twenty megabytes", "")
	news := func(sid string, a api.Actor) string { return typed(t, s, sid, a, "hi") }
	c := news("b1", bob)
	if !strings.Contains(c, "[decision] invoices are numbered") {
		t.Fatalf("what holds is news:\n%s", c)
	}
	for _, x := range []string{"CSV", "at two", "ten megabytes", "omitted"} {
		if strings.Contains(c, x) {
			t.Errorf("the reader's own change is unknown to the news, %q:\n%s", x, c)
		}
	}
	c = news("c1", carol)
	for _, x := range []string{fmt.Sprintf("[decision, replaces #%d] exports are written as Parquet", csv), fmt.Sprintf("[hidden #%d of Alice] nightly", jobs),
		fmt.Sprintf("[edited #%d of Alice] uploads are limited to twenty", limit)} {
		if !strings.Contains(c, x) {
			t.Errorf("no %q in\n%s", x, c)
		}
	}
	if strings.Contains(c, "[decision] exports") || strings.Contains(c, "[decision] nightly") || strings.Contains(c, "[decision] uploads") {
		t.Errorf("stale records:\n%s", c)
	}
	// a replacement that was itself replaced is stale as well
	rememberQ(t, s, alice, "exports are written as Avro", parquet)
	ev(t, s, api.SessionStart, "c2", carol, nil)
	avro := rememberQ(t, s, alice, "queues are kept in Postgres", rememberQ(t, s, alice, "queues are kept in Redis").ID).ID
	rememberQ(t, s, carol, "queues are kept in Kafka", avro)
	if c := news("c2", carol); strings.Contains(c, "queues") {
		t.Errorf("a replaced replacement:\n%s", c)
	}
}

// Only a whole retired text of 25 characters or more is taken out of the answer of team_ask.
func TestRetiredTextsAreCutWhole(t *testing.T) {
	s := newSvc(t, core.Config{})
	const long = "exports are written as CSV"
	for _, x := range []string{"test", "short decision text", long} {
		reviseQ(t, s, alice, rememberQ(t, s, alice, x).ID, api.ActionHide, "", "")
	}
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Text = "The latest tests pass; short decision text. Then " + long + "2 and re" + long + ", but (" + long + ")."
	})
	r, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "how did it go?", Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []string{"The latest tests pass; short decision text.", long + "2", "re" + long + ",", "but ([a decision that was replaced, edited or hidden since])."} {
		if !strings.Contains(r.AutoAnswer, x) {
			t.Errorf("no %q in\n%s", x, r.AutoAnswer)
		}
	}
}

// A decision edited while the same old text is being recorded: the text is recorded, it is not
// taken for the decision that says something else by now.
func TestRememberDuringEdit(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	first := rememberQ(t, s, alice, "sessions live in Redis").ID
	second := rememberQ(t, s, alice, "sessions live in memory").ID
	type res struct {
		r   api.RememberResponse
		err error
	}
	done := make(chan res, 1)
	holding(t, pool, fmt.Sprintf("SELECT 1 FROM knowledge WHERE id=%d FOR UPDATE", first), func(tx pgx.Tx, waited func()) {
		go func() {
			r, err := s.Remember(ctx, api.RememberRequest{Actor: bob, Repo: repo, Text: "sessions live in Redis", Supersedes: []int64{second}})
			done <- res{r, err}
		}()
		waited()
		for _, q := range []string{"UPDATE knowledge SET text='sessions live in Rabbit', norm_key='sessions live in rabbit' WHERE id=$1",
			"UPDATE docs SET text='sessions live in Rabbit' WHERE source='decision' AND ref=$1::bigint::text"} {
			if _, err := tx.Exec(ctx, q, first); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})
	x := <-done
	if x.err != nil || !x.r.Stored || x.r.ID == first || x.r.Existing != nil {
		t.Fatalf("%+v %v", x.r, x.err)
	}
	h, err := s.History(ctx, second, "")
	if err != nil || h.Decision.ReplacedBy != x.r.ID {
		t.Fatalf("replaced by %+v, want #%d (%v)", h.Decision, x.r.ID, err)
	}
	links(t, pool)
}

// The answer to a hiding says where the text stays.
func TestHideNote(t *testing.T) {
	s := newSvc(t, core.Config{})
	id := rememberQ(t, s, alice, "nightly jobs run at two").ID
	r := reviseQ(t, s, alice, id, api.ActionHide, "", "")
	if !strings.Contains(r.Note, "the feed and its history keep it") {
		t.Fatalf("note: %s", r.Note)
	}
	feedUntil(t, s, repo, func(fs []core.FeedItem) bool {
		n := 0
		for _, f := range fs {
			if strings.Contains(f.Text, "nightly jobs run at two") {
				n++
			}
		}
		return n == 2
	})
}
