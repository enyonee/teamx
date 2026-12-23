package core_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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

// Not only the record: no event of a decision shows a text that does not hold any more, and a
// text that holds, or the message about a hiding, is shown.
func TestNewsCheckEveryEventOfADecision(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	carol := api.Actor{Name: "Carol", Email: "carol@example.com", Host: "c"}
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.SessionStart, "c1", carol, nil)
	// corrected by the author, then hidden by the reader
	jobs := rememberQ(t, s, alice, "nightly jobs run at two").ID
	reviseQ(t, s, alice, jobs, api.ActionEdit, "nightly jobs run at three", "")
	reviseQ(t, s, bob, jobs, api.ActionHide, "", "")
	// restored after a replacement, then edited by the reader
	csv := rememberQ(t, s, alice, "exports are written as CSV").ID
	rememberQ(t, s, alice, "exports are written as Parquet", csv)
	reviseQ(t, s, alice, csv, api.ActionRestore, "", "")
	reviseQ(t, s, bob, csv, api.ActionEdit, "exports are written as Avro", "")
	// recorded again as another kind instead of its replacement, then hidden by the reader
	redis := rememberQ(t, s, alice, "queues are kept in Redis").ID
	kafka := rememberQ(t, s, alice, "queues are kept in Kafka", redis).ID
	if _, err := s.Remember(ctx, api.RememberRequest{Actor: alice, Repo: repo, Kind: "lesson", Text: "queues are kept in Redis", Supersedes: []int64{kafka}}); err != nil {
		t.Fatal(err)
	}
	reviseQ(t, s, bob, redis, api.ActionHide, "", "")
	// the old text ends with the new one
	tag := rememberQ(t, s, alice, "[infra] pictures are resized by a lambda").ID
	reviseQ(t, s, bob, tag, api.ActionEdit, "pictures are resized by a lambda", "")
	// edited and still so
	limit := rememberQ(t, s, alice, "uploads are limited to ten megabytes").ID
	reviseQ(t, s, alice, limit, api.ActionEdit, "uploads are limited to twenty megabytes", "typo")
	// an event of a version that did not name the decision
	if _, err := pool.Exec(ctx, `INSERT INTO events(session_id,user_key,user_name,repo,kind,text)
		VALUES ('', 'alice@example.com', 'Alice', $1, 'knowledge', '[decision] invoices are numbered per year')`, repo); err != nil {
		t.Fatal(err)
	}
	c := typed(t, s, "b1", bob, "hi")
	for _, x := range []string{"nightly", "as CSV", "queues", "[infra]", "ten megabytes", "omitted"} {
		if strings.Contains(c, x) {
			t.Errorf("%q does not hold any more:\n%s", x, c)
		}
	}
	for _, x := range []string{fmt.Sprintf("[edited #%d, reason: typo] uploads are limited to twenty", limit), "invoices are numbered"} {
		if !strings.Contains(c, x) {
			t.Errorf("no %q in\n%s", x, c)
		}
	}
	if c := typed(t, s, "c1", carol, "hi"); !strings.Contains(c, fmt.Sprintf("[hidden #%d of Alice] queues are kept in Redis", redis)) {
		t.Errorf("the hiding itself is news:\n%s", c)
	}
}

// repeat marks a decision as a repetition of another one, as the background comparison does.
func repeat(t *testing.T, pool *pgxpool.Pool, id, of int64) {
	t.Helper()
	for _, q := range []string{"UPDATE knowledge SET duplicate_of=$2, origin='auto' WHERE id=$1 AND $2>0",
		"DELETE FROM docs WHERE source='decision' AND ref=$1::bigint::text AND $2::bigint>0"} {
		if _, err := pool.Exec(ctx, q, id, of); err != nil {
			t.Fatal(err)
		}
	}
}

// Repetitions do not follow the decision they repeat to another text; they do follow it when it is
// hidden, or when only its punctuation changed.
func TestEditLetsRepetitionsGo(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	first := rememberQ(t, s, alice, "request timeouts are ten seconds").ID
	second := rememberQ(t, s, alice, "a request times out after ten seconds").ID
	hidden := rememberQ(t, s, alice, "ten seconds is the timeout of a request").ID
	reviseQ(t, s, alice, hidden, api.ActionHide, "", "")
	repeat(t, pool, second, first)
	repeat(t, pool, hidden, first)
	docs := func(id int64) (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM docs WHERE source='decision' AND ref=$1::bigint::text", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	again := func() api.RememberResponse { return rememberQ(t, s, bob, "a request times out after ten seconds") }

	reviseQ(t, s, alice, first, api.ActionEdit, "Request timeouts are ten seconds.", "")
	if r := again(); r.Existing == nil || r.Existing.ID != first || docs(second) != 0 {
		t.Fatalf("after a change of punctuation: %+v", r)
	}
	reviseQ(t, s, alice, first, api.ActionHide, "", "")
	if r := again(); r.Stored || r.Existing == nil || r.Existing.ID != first || r.Existing.Status != api.StatusHidden || docs(second) != 0 {
		t.Fatalf("a repetition comes up instead of the hidden decision: %+v", r)
	}
	reviseQ(t, s, alice, first, api.ActionRestore, "", "")
	reviseQ(t, s, alice, first, api.ActionEdit, "cookies live for a week", "")
	if r := again(); r.Existing == nil || r.Existing.ID != second || r.Existing.Status != api.StatusCurrent || docs(second) != 1 {
		t.Fatalf("the text is lost: %+v, %d search documents", r, docs(second))
	}
	if h, err := s.History(ctx, hidden, ""); err != nil || h.Decision.Status != api.StatusHidden || docs(hidden) != 0 {
		t.Fatalf("a hidden repetition came back: %+v %v", h.Decision, err)
	}
	links(t, pool)
}

// The text of a repetition recorded while the decision it repeats is being edited is not taken for
// the edited one.
func TestRememberRepetitionDuringEdit(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	first := rememberQ(t, s, alice, "request timeouts are ten seconds").ID
	second := rememberQ(t, s, alice, "a request times out after ten seconds").ID
	repeat(t, pool, second, first)
	edited, got := make(chan error, 1), make(chan api.RememberResponse, 1)
	// the edit waits for the last thing it writes, with its locks held
	holding(t, pool, "LOCK TABLE knowledge_history IN SHARE MODE", func(tx pgx.Tx, waited func()) {
		go func() {
			_, err := s.Revise(ctx, api.ReviseRequest{Actor: alice, ID: first, Action: api.ActionEdit, Text: "cookies live for a week"})
			edited <- err
		}()
		waited()
		go func() {
			r, err := s.Remember(ctx, api.RememberRequest{Actor: bob, Repo: repo, Text: "a request times out after ten seconds"})
			if err != nil {
				t.Error(err)
			}
			got <- r
		}()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) { // it waits for the edit
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
				AND query LIKE '%FOR NO KEY UPDATE' AND wait_event_type='Lock' AND query LIKE '%FROM knowledge%'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				break
			}
			if time.Now().After(end) {
				t.Fatal("the recording does not wait for the edit")
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})
	if err := <-edited; err != nil {
		t.Fatal(err)
	}
	if r := <-got; r.Existing == nil || r.Existing.ID != second || r.Existing.Status != api.StatusCurrent {
		t.Fatalf("%+v", r)
	}
}

// A repetition let go by an edit is compared again: it is marked again only when the new text still
// says the same.
func TestRepetitionsComparedAfterEdit(t *testing.T) {
	pool := testpg.Pool(t)
	hasVector(t, pool)
	a := newEmbedAPI(t, func(_ *http.Request, text string) ([]float64, bool) {
		if strings.Contains(text, "cookies") {
			return at(0.9), true
		}
		return at(0), true
	})
	s := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: a.URL, APIKey: "k"}})
	first := rememberQ(t, s, alice, "request timeouts are ten seconds").ID
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) { e.Text = "Decision: a request times out after ten seconds" })
	second := idOf(t, pool, "Decision: a request times out after ten seconds")
	check := func(when string, want int64) {
		t.Helper()
		if err := s.EmbedPending(ctx); err != nil {
			t.Fatal(err)
		}
		var of int64
		if err := pool.QueryRow(ctx, "SELECT COALESCE(duplicate_of, 0) FROM knowledge WHERE id=$1", second).Scan(&of); err != nil || of != want {
			t.Fatalf("%s: repeats #%d, want #%d (%v)", when, of, want, err)
		}
	}
	check("recorded", first)
	reviseQ(t, s, alice, first, api.ActionEdit, "requests time out after 10 s", "")
	check("other words", first)
	reviseQ(t, s, alice, first, api.ActionEdit, "cookies live for a week", "")
	check("another text", 0)
}
