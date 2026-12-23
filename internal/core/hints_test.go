package core_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
	"github.com/jackc/pgx/v5/pgxpool"
)

const hintHead = "Team decisions on this topic"

func typed(t *testing.T, s *core.Service, sid string, a api.Actor, text string) string {
	t.Helper()
	return ev(t, s, api.Prompt, sid, a, func(e *api.Event) { e.Text = text }).Context
}

func hasVector(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	var have bool
	_ = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema()
		AND table_name='knowledge' AND column_name='embedding')`).Scan(&have)
	if !have {
		t.Skip("pgvector is not installed in the test database")
	}
}

// Without embeddings: decisions about the prompt are shown once per session, the ones that name
// its card first; an unrelated, short or automatic prompt brings none.
func TestHintsByWords(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "b1", bob, nil) // before the decisions: its digest shows none of them
	cache := rememberQ(t, s, alice, "Кеш профилей хранится в Redis десять минут").ID
	card := rememberQ(t, s, alice, "ABC-12: invoices are numbered per year").ID
	rememberQ(t, s, alice, "ABC-123: release notes are written by hand")
	gone := rememberQ(t, s, alice, "Кеш профилей хранится в памяти процесса").ID
	reviseQ(t, s, alice, gone, api.ActionHide, "", "")
	for i := range 8 { // more news than one block lists: the first ones are not in it
		ev(t, s, api.SessionStart, fmt.Sprintf("a%d", i), alice, nil)
		ev(t, s, api.TurnEnd, fmt.Sprintf("a%d", i), alice, func(e *api.Event) { e.Text = "looked around" })
	}
	if c := typed(t, s, "b1", bob, "да"); strings.Contains(c, hintHead) {
		t.Fatalf("a short answer:\n%s", c)
	}
	for _, x := range []string{"напиши письмо клиенту про перенос встречи", "<task-notification>кеш профилей в Redis</task-notification>",
		"[IMPORTANT: You are running as a scheduled cron job] профили и кеш"} {
		sid := fmt.Sprintf("b-%d", len(x))
		ev(t, s, api.SessionStart, "x"+sid, bob, func(e *api.Event) { e.Repo = "elsewhere" })
		if c := typed(t, s, sid, bob, x); strings.Contains(c, hintHead) {
			t.Fatalf("%q:\n%s", x, c)
		}
	}
	c := typed(t, s, "b1", bob, "почему профиль берётся из кеша и сколько он живёт?")
	if !strings.Contains(c, fmt.Sprintf("- #%d [Alice, ", cache)) || strings.Contains(c, "в памяти") || strings.Contains(c, "invoices") ||
		!strings.HasPrefix(c, "[teamx]\nteamx rule: ") {
		t.Fatalf("hint:\n%s", c)
	}
	if c := typed(t, s, "b1", bob, "ещё раз: профиль и кеш, сколько он живёт?"); strings.Contains(c, hintHead) {
		t.Fatalf("shown twice:\n%s", c)
	}
	// a resumed or compacted session holds what it was shown; a new one does not
	ev(t, s, api.SessionStart, "b1", bob, func(e *api.Event) { e.Source = "compact" })
	if c := typed(t, s, "b1", bob, "и снова профиль и кеш, сколько он живёт?"); strings.Contains(c, hintHead) {
		t.Fatalf("shown again after compaction:\n%s", c)
	}
	c = typed(t, s, "b1", bob, "возьми ABC-12 и начни с тестов")
	if !strings.Contains(c, fmt.Sprintf("- #%d ", card)) || strings.Contains(c, "ABC-123") {
		t.Fatalf("by the card:\n%s", c)
	}
	// the new wording of a decision is news to a session that saw the old one
	reviseQ(t, s, bob, cache, api.ActionEdit, "Кеш профилей хранится в Redis один час", "")
	if c := typed(t, s, "b1", bob, "профиль и кеш, сколько он живёт теперь?"); !strings.Contains(c, "один час") {
		t.Fatalf("edited:\n%s", c)
	}
	off := newSvc(t, core.Config{Hints: core.HintConfig{Max: -1}})
	rememberQ(t, off, alice, "Кеш профилей хранится в Redis десять минут")
	if c := typed(t, off, "b1", bob, "почему профиль берётся из кеша и сколько он живёт?"); strings.Contains(c, hintHead) {
		t.Fatalf("turned off:\n%s", c)
	}
}

// At most three, each cut; what the session's own turn recorded, and what its digest or the feed
// already shows, is left out; the block keeps its bound.
func TestHintsBounded(t *testing.T) {
	s := newSvc(t, core.Config{})
	long := strings.Repeat("подробности ", 80)
	for i := range 6 {
		rememberQ(t, s, alice, fmt.Sprintf("Очередь доставки, правило %d: повтор через минуту. %s", i, long))
	}
	d := ev(t, s, api.SessionStart, "b1", bob, nil).Context
	if n := strings.Count(d, "[Alice, "); n != 3 || len(d) > 4300 {
		t.Fatalf("%d decisions in a digest of %d bytes:\n%s", n, len(d), d)
	}
	c := typed(t, s, "b1", bob, "как устроен повтор в очереди доставки?")
	if n := strings.Count(c, "[Alice, "); n != 3 || !strings.Contains(c, "правило 2") || strings.Contains(c, "правило 5") {
		t.Fatalf("%d:\n%s", n, c)
	}
	for _, l := range strings.Split(c, "\n") {
		if strings.HasPrefix(l, "- #") && len([]rune(l)) > 340 {
			t.Fatalf("a line of %d", len([]rune(l)))
		}
	}
	ev(t, s, api.TurnEnd, "c1", bob, func(e *api.Event) {
		e.Text = "Decision: архив счетов лежит в отдельной таблице"
	})
	if c := typed(t, s, "c1", bob, "где лежит архив счетов, в какой таблице?"); strings.Contains(c, "архив счетов") {
		t.Fatalf("its own decision:\n%s", c)
	}
	// a decision of the news is not repeated below them
	ev(t, s, api.SessionStart, "b2", bob, nil)
	rememberQ(t, s, alice, "логотип рисует студия")
	if c := typed(t, s, "b2", bob, "кто рисует логотип, наша студия?"); strings.Count(c, "логотип рисует") != 1 {
		t.Fatalf("news:\n%s", c)
	}
	// a full inbox leaves no room: the hints are not claimed and come later
	small := core.New(testpg.Pool(t), core.Config{DigestChars: 1300})
	ev(t, small, api.SessionStart, "b1", bob, nil)
	ev(t, small, api.SessionStart, "a1", alice, nil)
	typed(t, small, "b1", bob, "hi")
	rememberQ(t, small, bob, "логотип рисует студия")
	if _, err := small.Ask(ctx, api.AskRequest{Actor: alice, ToUser: "bob", Question: strings.Repeat("слово ", 80), Repo: repo, SessionID: "a1"}); err != nil {
		t.Fatal(err)
	}
	if c := typed(t, small, "b1", bob, "кто рисует логотип, наша студия?"); strings.Contains(c, hintHead) {
		t.Fatalf("no room:\n%s", c)
	}
	if c := typed(t, small, "b1", bob, "так кто рисует логотип, студия?"); !strings.Contains(c, hintHead) {
		t.Fatalf("later:\n%s", c)
	}
}

// With embeddings the measure is the meaning: a floor and an allowance from the closest. A decision
// not embedded yet is found by words; a re-worded one is embedded anew.
func TestHintsByMeaning(t *testing.T) {
	var calls atomic.Int32
	srv := fakeEmbedder(t, &calls)
	pool := testpg.Pool(t)
	hasVector(t, pool)
	s := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: srv.URL, APIKey: "k"}, Hints: core.HintConfig{Distance: 0.7, Margin: 0.2, Wait: 5 * time.Second}})
	typed(t, s, "b0", bob, "which database holds events today")
	if calls.Load() != 0 {
		t.Fatal("a prompt was embedded with nothing to compare it with")
	}
	near := rememberQ(t, s, alice, "postgres holds events").ID
	far := rememberQ(t, s, alice, "events of the summer party are planned by marketing in june").ID
	if err := s.EmbedPending(ctx); err != nil {
		t.Fatal(err)
	}
	c := typed(t, s, "b1", bob, "which database holds events")
	if !strings.Contains(c, fmt.Sprintf("- #%d ", near)) || strings.Contains(c, fmt.Sprintf("- #%d ", far)) {
		t.Fatalf("by meaning:\n%s", c)
	}
	if c := typed(t, s, "b2", bob, "translate this letter into French please"); strings.Contains(c, hintHead) {
		t.Fatalf("unrelated:\n%s", c)
	}
	fresh := rememberQ(t, s, alice, "thumbnails are rendered by imgproxy").ID
	if c := typed(t, s, "b3", bob, "who renders thumbnails, imgproxy?"); !strings.Contains(c, fmt.Sprintf("- #%d ", fresh)) {
		t.Fatalf("not embedded yet:\n%s", c)
	}
	reviseQ(t, s, alice, near, api.ActionEdit, "clickhouse holds metrics", "")
	if err := s.EmbedPending(ctx); err != nil {
		t.Fatal(err)
	}
	if c := typed(t, s, "b4", bob, "where are metrics, in clickhouse"); !strings.Contains(c, fmt.Sprintf("- #%d ", near)) {
		t.Fatalf("after the edit:\n%s", c)
	}
	r := rememberQ(t, s, bob, "clickhouse holds metrics forever")
	if len(r.Similar) == 0 || r.Similar[0].ID != near || !strings.Contains(r.Note, "supersedes") {
		t.Fatalf("similar: %+v", r)
	}
}

// A slow or broken embedding API costs three prompts the bounded wait; the hints then go by words.
func TestHintsSlowEmbeddings(t *testing.T) {
	var calls atomic.Int32
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(stop)
	pool := testpg.Pool(t)
	hasVector(t, pool)
	s := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: srv.URL, APIKey: "k"}, Hints: core.HintConfig{Wait: 200 * time.Millisecond}})
	plain := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: "", APIKey: ""}})
	rememberQ(t, plain, alice, "thumbnails are rendered by imgproxy")
	t0 := time.Now()
	for i := range 5 {
		if c := typed(t, s, fmt.Sprintf("b%d", i), bob, "who renders thumbnails, imgproxy?"); !strings.Contains(c, hintHead) {
			t.Fatalf("by words:\n%s", c)
		}
	}
	if d := time.Since(t0); calls.Load() != 3 || d > 3*time.Second {
		t.Fatalf("%d calls, %s", calls.Load(), d)
	}
}
