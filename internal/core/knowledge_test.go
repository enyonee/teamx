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
	"github.com/jackc/pgx/v5/pgxpool"
)

func rememberQ(t *testing.T, s *core.Service, a api.Actor, text string, supersedes ...int64) api.RememberResponse {
	t.Helper()
	r, err := s.Remember(ctx, api.RememberRequest{Actor: a, Repo: repo, Text: text, Supersedes: supersedes})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func reviseQ(t *testing.T, s *core.Service, a api.Actor, id int64, action, text, reason string) api.ReviseResponse {
	t.Helper()
	r, err := s.Revise(ctx, api.ReviseRequest{Actor: a, ID: id, Action: action, Text: text, Reason: reason})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// links fails when a replacement points to itself, forms a ring, or a search document disagrees
// with the state of its decision.
func links(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	var ring, docs int
	if err := pool.QueryRow(ctx, `WITH RECURSIVE c(start, next, n) AS (SELECT id, superseded_by, 1 FROM knowledge
		UNION ALL SELECT c.start, k.superseded_by, n+1 FROM knowledge k JOIN c ON k.id=c.next WHERE n < 50)
		SELECT count(*) FROM c WHERE next=start OR n >= 50`).Scan(&ring); err != nil || ring != 0 {
		t.Fatalf("ring of replacements: %d %v", ring, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM knowledge k WHERE
		(superseded_by IS NULL AND hidden_at IS NULL AND duplicate_of IS NULL)
		<> ((SELECT count(*) FROM docs d WHERE d.source=k.kind AND d.ref=k.id::text AND d.text=k.text AND d.user_key=k.user_key) = 1)`).Scan(&docs); err != nil || docs != 0 {
		t.Fatalf("search documents out of step: %d %v", docs, err)
	}
}

// A replaced decision leaves the digest, team_ask, the standup and the handoff; the search lists
// it last and says what replaced it.
func TestSupersede(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-a")
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Task = "feat-a"
		e.Text = "Exports are done.\nDecision: exports are written as CSV with semicolons"
	})
	ev(t, s, api.SessionEnd, "a1", alice, func(e *api.Event) { e.Task = "feat-a" })
	var old int64
	if err := pool.QueryRow(ctx, "SELECT id FROM knowledge").Scan(&old); err != nil {
		t.Fatal(err)
	}
	r := rememberQ(t, s, bob, "exports are written as Parquet files", old)
	if !r.Stored || len(r.Superseded) != 1 || r.Superseded[0] != old {
		t.Fatalf("%+v", r)
	}
	for _, x := range r.Similar {
		if x.ID == old || x.ID == r.ID {
			t.Fatalf("similar lists the replaced or the new one: %+v", r.Similar)
		}
	}
	links(t, pool)
	d := ev(t, s, api.SessionStart, "b1", bob, func(e *api.Event) { e.Task = "feat-a" }).Context
	i := strings.Index(d, "Decisions and findings in this repository:")
	if i < 0 || !strings.Contains(d[i:], fmt.Sprintf("- #%d [Bob,", r.ID)) || strings.Contains(d[i:], "CSV") || strings.Contains(d, "decisions: Decision: exports") {
		t.Fatalf("digest:\n%s", d)
	}
	ask, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "how are exports written?", Repo: repo})
	if err != nil || strings.Contains(ask.AutoAnswer, "CSV") || !strings.Contains(ask.AutoAnswer, "Exports are done") {
		t.Fatalf("ask: %+v %v", ask, err)
	}
	st, err := s.Standup(ctx, time.Hour, repo, "alice")
	if err != nil || len(st.People) != 1 || len(st.People[0].Decisions) != 0 {
		t.Fatalf("standup: %+v %v", st, err)
	}
	if h, err := s.Handoffs(ctx, repo, "feat-a"); err != nil || len(h.Handoffs) != 1 || len(h.Handoffs[0].Decisions) != 0 {
		t.Fatalf("handoff: %+v %v", h, err)
	}
	res, err := s.Search(ctx, "exports written", repo, 10)
	if err != nil || len(res.Hits) < 2 {
		t.Fatalf("%+v %v", res, err)
	}
	last := res.Hits[len(res.Hits)-1]
	if last.ReplacedBy != r.ID || !strings.HasPrefix(last.Snippet, fmt.Sprintf("[replaced by #%d: exports are written as Parquet", r.ID)) {
		t.Fatalf("search: %+v", res.Hits)
	}
	// the session quotes its old decision: it does not come back
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) { e.Text = "Decision: exports are written as CSV with semicolons" })
	if h, err := s.History(ctx, old, ""); err != nil || h.Decision.Status != api.StatusReplaced || h.Decision.ReplacedBy != r.ID ||
		len(h.Changes) != 1 || h.Changes[0].Action != api.ActionReplace || h.Changes[0].User != "Bob" || !strings.Contains(h.Changes[0].Before, "CSV") {
		t.Fatalf("history: %+v %v", h, err)
	}
	// a lost answer: the same request again is no error and changes nothing
	if again := rememberQ(t, s, bob, "exports are written as Parquet files", old); again.Stored || len(again.Superseded) != 1 {
		t.Fatalf("retry: %+v", again)
	}
	// back to the first: its text, in place of what replaced it
	if back := rememberQ(t, s, alice, "Decision: exports are written as CSV with semicolons", r.ID); !back.Stored || back.ID != old {
		t.Fatalf("back: %+v", back)
	}
	links(t, pool)
	h, err := s.History(ctx, old, "")
	if err != nil || h.Decision.Status != api.StatusCurrent || len(h.Decision.Replaces) != 1 || h.Decision.Replaces[0] != r.ID {
		t.Fatalf("back: %+v %v", h, err)
	}
	if h, err := s.Handoffs(ctx, repo, "feat-a"); err != nil || len(h.Handoffs) != 1 || len(h.Handoffs[0].Decisions) != 1 {
		t.Fatalf("handoff after the return: %+v %v", h, err)
	}
}

func TestSupersedeRefusals(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	a := rememberQ(t, s, alice, "sessions live in Redis").ID
	b := rememberQ(t, s, alice, "sessions live in Postgres", a).ID
	hidden := rememberQ(t, s, alice, "nightly jobs run at two").ID
	reviseQ(t, s, alice, hidden, api.ActionHide, "", "")
	other, err := s.Remember(ctx, api.RememberRequest{Actor: alice, Repo: "github.com/acme/site", Text: "pages are static"})
	if err != nil {
		t.Fatal(err)
	}
	count := func() (n int) {
		_ = pool.QueryRow(ctx, "SELECT count(*) FROM knowledge").Scan(&n)
		return n
	}
	before := count()
	for name, x := range map[string]struct {
		text string
		ids  []int64
		want int
	}{
		"missing":          {"new one", []int64{b, 999999}, http.StatusNotFound},
		"other repository": {"new one", []int64{other.ID}, http.StatusBadRequest},
		"itself":           {"sessions live in Postgres", []int64{b}, http.StatusBadRequest},
		"already replaced": {"new one", []int64{a}, http.StatusConflict},
		"hidden":           {"new one", []int64{hidden}, http.StatusConflict},
		"hidden text":      {"nightly jobs run at two", []int64{b}, http.StatusConflict},
	} {
		_, err := s.Remember(ctx, api.RememberRequest{Actor: bob, Repo: repo, Text: x.text, Supersedes: x.ids})
		if status(err) != x.want || !strings.Contains(err.Error(), "nothing was recorded") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if count() != before {
		t.Fatal("a refused request recorded something")
	}
	// the text of a hidden or replaced decision: said, not swallowed
	for id, text := range map[int64]string{hidden: "Nightly jobs run at two.", a: "sessions live in Redis"} {
		r := rememberQ(t, s, bob, text)
		if r.Stored || r.Existing == nil || r.Existing.ID != id || !strings.HasPrefix(r.Note, "NOT recorded") {
			t.Fatalf("%s: %+v", text, r)
		}
	}
	if r := rememberQ(t, s, bob, "sessions live in Postgres"); r.Stored || r.Existing == nil || r.Existing.Status != api.StatusCurrent {
		t.Fatalf("%+v", r)
	}
	links(t, pool)
}

// Of replacements of one decision at the same time one wins; two that replace each other leave no ring.
func TestConcurrentSupersede(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	target := rememberQ(t, s, alice, "the queue is RabbitMQ").ID
	var won, lost atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			_, err := s.Remember(ctx, api.RememberRequest{Actor: bob, Repo: repo, Text: fmt.Sprintf("the queue is variant %d", i), Supersedes: []int64{target}})
			switch status(err) {
			case 200:
				won.Add(1)
			case http.StatusConflict:
				lost.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 || lost.Load() != 7 {
		t.Fatalf("won %d, lost %d", won.Load(), lost.Load())
	}
	for i := range 10 {
		x, y := fmt.Sprintf("left option %d", i), fmt.Sprintf("right option %d", i)
		a, b := rememberQ(t, s, alice, x).ID, rememberQ(t, s, bob, y).ID
		for _, r := range []api.RememberRequest{{Actor: alice, Text: x, Supersedes: []int64{b}}, {Actor: bob, Text: y, Supersedes: []int64{a}}} {
			r.Repo = repo
			wg.Go(func() {
				if _, err := s.Remember(ctx, r); err != nil && status(err) != http.StatusConflict {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		var current int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM knowledge WHERE id IN ($1,$2) AND superseded_by IS NULL", a, b).Scan(&current); err != nil || current != 1 {
			t.Fatalf("%d current of two that replace each other, %v", current, err)
		}
	}
	links(t, pool)
}

func TestReviseAndHistory(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	id := rememberQ(t, s, alice, "uploads are limited to ten megabytes").ID
	prompt(t, s, "b1", bob)

	secret := "sk-" + strings.Repeat("a1B2", 10)
	r := reviseQ(t, s, bob, id, api.ActionEdit, "uploads are limited to twenty megabytes", "the limit was raised, key "+secret)
	if !r.Changed || r.Decision.User != "Alice" || r.Decision.Text != "uploads are limited to twenty megabytes" {
		t.Fatalf("%+v", r)
	}
	links(t, pool)
	if up := prompt(t, s, "a1", alice).Context; !strings.Contains(up, fmt.Sprintf("Bob [knowledge] [edited #%d of Alice, reason: the limit was raised", id)) {
		t.Fatalf("feed:\n%s", up)
	}
	if again := reviseQ(t, s, bob, id, api.ActionEdit, "uploads are limited to twenty megabytes", ""); again.Changed {
		t.Fatalf("%+v", again)
	}
	// a session that repeats the old wording does not record it again; a person may
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) { e.Text = "Decision: uploads are limited to ten megabytes" })
	if res, err := s.Search(ctx, "ten", repo, 5); err != nil || len(res.Hits) != 1 || res.Hits[0].Kind != "session" {
		t.Fatalf("the old text is back: %+v %v", res, err)
	}
	reviseQ(t, s, alice, id, api.ActionHide, "", "moved to the gateway")
	links(t, pool)
	if res, err := s.Search(ctx, "twenty", repo, 5); err != nil || len(res.Hits) != 0 {
		t.Fatalf("hidden but found: %+v %v", res, err)
	}
	if _, err := s.Revise(ctx, api.ReviseRequest{Actor: bob, ID: id, Action: api.ActionEdit, Text: "x y z"}); status(err) != http.StatusConflict {
		t.Fatalf("edit of a hidden one: %v", err)
	}
	// found among the latest changes, and brought back
	last, err := s.History(ctx, 0, repo)
	if err != nil || last.Decision != nil || len(last.Changes) != 2 || last.Changes[0].Action != api.ActionHide || last.Changes[0].DecisionID != id {
		t.Fatalf("%+v %v", last, err)
	}
	if r := reviseQ(t, s, bob, id, api.ActionRestore, "", ""); !r.Changed || r.Decision.Status != api.StatusCurrent {
		t.Fatalf("%+v", r)
	}
	links(t, pool)
	h, err := s.History(ctx, id, "")
	if err != nil || len(h.Changes) != 3 {
		t.Fatalf("%+v %v", h, err)
	}
	c := h.Changes[0]
	if c.Action != api.ActionEdit || c.User != "Bob" || c.Before != "uploads are limited to ten megabytes" ||
		c.After != "uploads are limited to twenty megabytes" || !strings.Contains(c.Reason, "raised") || strings.Contains(c.Reason, secret) {
		t.Fatalf("%+v", c)
	}
	// two decisions are never made the same
	other := rememberQ(t, s, bob, "downloads are not limited").ID
	if _, err := s.Revise(ctx, api.ReviseRequest{Actor: bob, ID: other, Action: api.ActionEdit, Text: "Uploads are limited to twenty megabytes."}); status(err) != http.StatusConflict {
		t.Fatalf("%v", err)
	}
	for _, r := range []api.ReviseRequest{{ID: id, Action: "delete"}, {ID: id, Action: api.ActionEdit}, {ID: id, Action: api.ActionHide, Text: "x"}} {
		r.Actor = bob
		if _, err := s.Revise(ctx, r); status(err) != http.StatusBadRequest {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	if _, err := s.Revise(ctx, api.ReviseRequest{Actor: bob, ID: 999999, Action: api.ActionHide}); status(err) != http.StatusNotFound {
		t.Fatal(err)
	}
	if _, err := s.History(ctx, 999999, ""); status(err) != http.StatusNotFound {
		t.Fatal(err)
	}
}

// A withdrawn agreement is hidden, keeps its history and what it was replaced by, and an
// acceptance brings it back.
func TestWithdrawnAgreementKeepsHistory(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "a1", alice, repo, "feat-a")
	startAt(t, s, "b1", bob, repo, "feat-b")
	q := askQ(t, s, api.AskRequest{Question: "I edit store.go first", Repo: repo, SessionID: "b1", Kind: api.KindAgreement})
	reply := func(text string, agreed bool) {
		replyQ(t, s, api.ReplyRequest{QuestionID: q, Answer: text, Agreed: agreed, SessionID: "a1"})
	}
	reply("fine", true)
	var id int64
	if err := pool.QueryRow(ctx, "SELECT id FROM knowledge").Scan(&id); err != nil {
		t.Fatal(err)
	}
	reply("no, I need it", false)
	links(t, pool)
	reply("fine", true)
	h, err := s.History(ctx, id, "")
	if err != nil || h.Decision.Status != api.StatusCurrent || len(h.Changes) != 2 || h.Changes[0].Action != api.ActionHide || h.Changes[1].Action != api.ActionRestore {
		t.Fatalf("%+v %v", h, err)
	}
	n := rememberQ(t, s, bob, "store.go is split, nobody waits", id).ID
	reply("no after all", false)
	links(t, pool)
	if h, err := s.History(ctx, id, ""); err != nil || h.Decision.Status != api.StatusHidden || h.Decision.ReplacedBy != n {
		t.Fatalf("%+v %v", h, err)
	}
}

// Merging two keys of a person that recorded the same text keeps replacements and history whole.
func TestMergeKeepsDecisionLinks(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	// rows of old: k and p recorded X (1, 2), Y (5, 6), Z (8, 9) alike. 3 -> 1; 2 -> 4 -> 1 -> 7: 1
	// goes and 2 stays, the chain must not close; 5 is current and 6 was hidden; 8 hidden, 9 -> 8
	exec(`INSERT INTO people(user_key,name) VALUES ('k','K'), ('p','P');
		INSERT INTO knowledge(id,user_key,repo,text,norm_key) VALUES (1,'k','r','X','x'),(2,'p','r','X','x'),(3,'p','r','A','a'),(4,'p','r','B','b'),
		  (5,'k','r','Y','y'),(6,'p','r','Y','y'),(7,'p','r','C','c'),(8,'k','r','Z','z'),(9,'p','r','Z','z');
		UPDATE knowledge SET superseded_by=7 WHERE id=1; UPDATE knowledge SET superseded_by=4 WHERE id=2;
		UPDATE knowledge SET superseded_by=1 WHERE id IN (3,4); UPDATE knowledge SET hidden_at=now() WHERE id IN (6,8);
		UPDATE knowledge SET superseded_by=8 WHERE id=9;
		INSERT INTO docs(user_key,repo,source,ref,text) SELECT user_key,repo,kind,id::text,text FROM knowledge
		  WHERE superseded_by IS NULL AND hidden_at IS NULL;
		INSERT INTO knowledge_history(knowledge_id,user_key,action,other_id) VALUES (1,'k','replace',7),(3,'k','replace',1),(5,'k','edit',NULL);
		INSERT INTO knowledge_seen(session_id,knowledge_id) VALUES ('s',1),('s',2),('s',5);
		SELECT teamx_merge_person('k','p')`)
	links(t, pool)
	check := func(sql string, want int) {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: %d, want %d, %v", sql, n, want, err)
		}
	}
	check("SELECT count(*) FROM knowledge", 6)
	check("SELECT superseded_by FROM knowledge WHERE id=2", 7)
	check("SELECT count(*) FROM knowledge WHERE id IN (3,4) AND superseded_by=2", 2)
	check("SELECT count(*) FROM knowledge WHERE id=6 AND hidden_at IS NULL", 1)
	check("SELECT count(*) FROM knowledge WHERE id=9 AND hidden_at IS NOT NULL AND superseded_by IS NULL", 1)
	check("SELECT count(*) FROM knowledge_history", 3)
	check("SELECT count(*) FROM knowledge_history WHERE knowledge_id=3 AND other_id=2", 1)
	check("SELECT count(*) FROM knowledge_seen", 2)
	if h, err := s.History(ctx, 2, ""); err != nil || len(h.Changes) != 1 || h.Changes[0].UserKey != "p" {
		t.Fatalf("%+v %v", h, err)
	}
	check("SELECT teamx_unmerge_person('k')", 0)
	links(t, pool)
}
