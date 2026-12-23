package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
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

// holding runs fn while a transaction holds what sql locks, with a function that waits until
// another connection waits for that transaction.
func holding(t *testing.T, pool *pgxpool.Pool, sql string, fn func(tx pgx.Tx, waited func())) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, sql); err != nil {
		t.Fatal(err)
	}
	pid := tx.Conn().PgConn().PID()
	fn(tx, func() {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			var n int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))", pid).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				return
			}
		}
		t.Fatal("nobody waits for the lock")
	})
}

// embedAPI is an embeddings API whose answers fn decides; it keeps the texts it was sent.
type embedAPI struct {
	*httptest.Server
	mu    sync.Mutex
	texts []string
}

func newEmbedAPI(t *testing.T, fn func(r *http.Request, text string) (vec []float64, ok bool)) *embedAPI {
	t.Helper()
	a := &embedAPI{}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		a.mu.Lock()
		a.texts = append(a.texts, req.Input...)
		a.mu.Unlock()
		var data []map[string]any
		for i, x := range req.Input {
			v, ok := fn(r, x)
			if !ok {
				http.Error(w, "broken", http.StatusInternalServerError)
				return
			}
			data = append(data, map[string]any{"index": i, "embedding": v})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *embedAPI) sent() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.texts...)
}

// at is a unit vector at a cosine distance from the first axis.
func at(distance float64) []float64 {
	v := make([]float64, 1536)
	v[0] = 1 - distance
	v[1] = math.Sqrt(1 - v[0]*v[0])
	return v
}

// A pasted log names thousands of codes: the beginning of the message is searched for, each code
// once and 20 at most, and the prompt does not wait.
func TestHintsManyCards(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	first := rememberQ(t, s, alice, "ABC-12: invoices are numbered per year").ID
	last := rememberQ(t, s, alice, "ABC-99: thumbnails are rendered by imgproxy").ID
	half := rememberQ(t, s, alice, "ABC-1234: exports are written as Parquet").ID
	if _, err := pool.Exec(ctx, `INSERT INTO knowledge(user_key,user_name,repo,kind,text,norm_key)
		SELECT 'alice@example.com', 'Alice', $1, 'decision', t, t FROM (SELECT 'filler number '||i||' '||repeat('lorem ipsum dolor ', 20) AS t FROM generate_series(1,300) i) x`, repo); err != nil {
		t.Fatal(err)
	}
	has := func(c string, id int64) bool { return strings.Contains(c, fmt.Sprintf("- #%d ", id)) }
	codes := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, " ERR-%d", 10000+i)
		}
		return b.String()
	}
	for _, n := range []int{100, 20000} {
		t0 := time.Now()
		c := typed(t, s, fmt.Sprintf("n%d", n), bob, "ABC-12"+codes(n))
		d := time.Since(t0)
		t.Logf("%d codes: %s", n, d)
		if d > 2*time.Second || !has(c, first) {
			t.Fatalf("%d codes, %s:\n%s", n, d, c)
		}
	}
	if c := typed(t, s, "repeated", bob, strings.Repeat("ERR-4321 ", 40)+"ABC-99"); !has(c, last) {
		t.Fatalf("a repeated code takes the room of others:\n%s", c)
	}
	if c := typed(t, s, "many", bob, "ABC-12"+codes(30)+" ABC-99"); !has(c, first) || has(c, last) {
		t.Fatalf("more than 20 codes:\n%s", c)
	}
	// the cut goes through ABC-12345: neither half of it is another card
	if c := typed(t, s, "cut", bob, strings.Repeat("я ", 996)+"ABC-12345 "); has(c, half) {
		t.Fatalf("half a code:\n%s", c)
	}
	if c := typed(t, s, "far", bob, strings.Repeat("я ", 1100)+"ABC-99"); has(c, last) {
		t.Fatalf("beyond the first 2000 characters:\n%s", c)
	}
}

// The whole search for a prompt is bounded, whatever is slow: the API, with a long --hint-wait, or
// the database. The limit is 2 s; the test leaves room for a busy machine.
func TestHintsTotal(t *testing.T) {
	pool := testpg.Pool(t)
	hasVector(t, pool)
	hung := newEmbedAPI(t, func(r *http.Request, _ string) ([]float64, bool) { <-r.Context().Done(); return nil, false })
	rememberQ(t, core.New(pool, core.Config{}), alice, "thumbnails are rendered by imgproxy")
	s := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: hung.URL, APIKey: "k"}, Hints: core.HintConfig{Wait: 10 * time.Second}})
	t0 := time.Now()
	c := typed(t, s, "b1", bob, "who renders thumbnails, imgproxy?")
	if d := time.Since(t0); d > 4*time.Second || !strings.Contains(c, hintHead) {
		t.Fatalf("hung API, %s:\n%s", d, c)
	}
	plain := core.New(pool, core.Config{})
	holding(t, pool, "LOCK TABLE knowledge_seen", func(pgx.Tx, func()) {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		t0 := time.Now()
		_, err := plain.HandleEvent(cctx, api.Event{Type: api.Prompt, SessionID: "b2", Actor: bob, Repo: repo, Text: "who renders thumbnails, imgproxy?"})
		if d := time.Since(t0); err != nil || d > 4*time.Second {
			t.Fatalf("slow database: %s %v", d, err)
		}
	})
}

// The defaults: a prompt waits half a second for the API; 0.60 is the floor and 0.05 the allowance.
func TestHintDefaults(t *testing.T) {
	pool := testpg.Pool(t)
	hasVector(t, pool)
	var slow atomic.Bool
	a := newEmbedAPI(t, func(_ *http.Request, text string) ([]float64, bool) {
		if slow.Load() {
			time.Sleep(500 * time.Millisecond)
		}
		switch text {
		case "alpha":
			return at(0.52), true
		case "beta":
			return at(0.55), true
		case "gamma":
			return at(0.585), true
		case "delta":
			return at(0.61), true
		}
		return at(0), true
	})
	s := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: a.URL, APIKey: "k"}})
	for _, x := range []string{"alpha", "beta", "gamma", "delta"} {
		rememberQ(t, s, alice, x)
	}
	if err := s.EmbedPending(ctx); err != nil {
		t.Fatal(err)
	}
	slow.Store(true)
	c := typed(t, s, "b1", bob, "something in quite other words")
	if !strings.Contains(c, "] alpha") || !strings.Contains(c, "] beta") || strings.Contains(c, "] gamma") || strings.Contains(c, "] delta") {
		t.Fatalf("hints:\n%s", c)
	}
	for _, x := range []string{"alpha", "beta"} { // gamma is the closest now, delta is beyond the floor
		reviseQ(t, s, bob, idOf(t, pool, x), api.ActionHide, "", "")
	}
	c = typed(t, s, "b2", bob, "something in quite other words")
	if !strings.Contains(c, "] gamma") || strings.Contains(c, "] delta") {
		t.Fatalf("floor:\n%s", c)
	}
}

func idOf(t *testing.T, pool *pgxpool.Pool, text string) (id int64) {
	t.Helper()
	if err := pool.QueryRow(ctx, "SELECT id FROM knowledge WHERE text=$1", text).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The API is left alone only after three failures in a row; the pause is announced once, however
// many prompts fail together, and nothing calls the API during it.
func TestEmbedPause(t *testing.T) {
	pool := testpg.Pool(t)
	hasVector(t, pool)
	var log lockedBuffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(was)
	var broken atomic.Bool
	var calls atomic.Int32
	arrived, release := make(chan struct{}, 100), make(chan struct{})
	var gate atomic.Bool
	a := newEmbedAPI(t, func(*http.Request, string) ([]float64, bool) {
		calls.Add(1)
		if gate.Load() {
			arrived <- struct{}{}
			<-release
		}
		return at(0), !broken.Load()
	})
	rememberQ(t, core.New(pool, core.Config{}), alice, "thumbnails are rendered by imgproxy")
	s := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: a.URL, APIKey: "k"}, Hints: core.HintConfig{Wait: 20 * time.Second, Total: 30 * time.Second}})
	n := 0
	one := func(fail bool) {
		broken.Store(fail)
		n++
		// each session is new: its card is empty, one text per call
		if c := typed(t, s, fmt.Sprintf("s%d", n), bob, "who renders thumbnails, imgproxy?"); !strings.Contains(c, hintHead) {
			t.Fatalf("no hints by words:\n%s", c)
		}
	}
	for _, fail := range []bool{true, true, false, true, true, false} {
		one(fail)
	}
	if calls.Load() != 6 || strings.Contains(log.String(), "embeddings keep") {
		t.Fatalf("%d calls; a success must reset the count\n%s", calls.Load(), log.String())
	}
	broken.Store(true)
	gate.Store(true)
	const burst = 20
	var wg sync.WaitGroup
	for i := range burst {
		wg.Go(func() {
			_, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: fmt.Sprintf("p%d", i), Actor: bob, Repo: repo, Text: "who renders thumbnails, imgproxy?"})
			if err != nil {
				t.Error(err)
			}
		})
	}
	for range burst { // all of them are under way before the first one fails
		select {
		case <-arrived:
		case <-time.After(15 * time.Second):
			t.Fatal("the burst did not reach the API")
		}
	}
	close(release)
	wg.Wait()
	gate.Store(false)
	before := calls.Load()
	for i := range burst {
		wg.Go(func() {
			_, _ = s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: fmt.Sprintf("q%d", i), Actor: bob, Repo: repo, Text: "who renders thumbnails, imgproxy?"})
		})
	}
	wg.Wait()
	if got := strings.Count(log.String(), "embeddings keep"); got != 1 || calls.Load() != before {
		t.Fatalf("%d warnings, %d calls during the pause\n%s", got, calls.Load()-before, log.String())
	}
}

// A prompt whose time was taken by the database gives the API less than --hint-wait: running out of
// that is no failure of the API. Running out of the whole wait is, also when it is cut by the total.
func TestEmbedPauseNotForSlowDatabase(t *testing.T) {
	pool := testpg.Pool(t)
	hasVector(t, pool)
	var calls atomic.Int32
	hung := newEmbedAPI(t, func(r *http.Request, _ string) ([]float64, bool) {
		calls.Add(1)
		<-r.Context().Done()
		return nil, false
	})
	rememberQ(t, core.New(pool, core.Config{}), alice, "thumbnails are rendered by imgproxy")
	embed := core.EmbedConfig{URL: hung.URL, APIKey: "k"}
	n := 0
	three := func(s *core.Service) func() { // three prompts at once
		var wg sync.WaitGroup
		for range 3 {
			n++
			sid := fmt.Sprintf("s%d", n)
			wg.Go(func() {
				if _, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: sid, Actor: bob, Repo: repo, Text: "who renders thumbnails, imgproxy?"}); err != nil {
					t.Error(err)
				}
			})
		}
		return wg.Wait
	}
	s := core.New(pool, core.Config{Embed: embed, Hints: core.HintConfig{Wait: 2 * time.Second, Total: 4 * time.Second}})
	holding(t, pool, "LOCK TABLE sessions", func(tx pgx.Tx, waited func()) {
		wait := three(s)
		waited()
		time.Sleep(2200 * time.Millisecond) // 1.3 s are left for the API
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		wait()
	})
	if got := calls.Load(); got != 3 {
		t.Fatalf("%d calls while the database was slow, want 3", got)
	}
	three(s)()
	if got := calls.Load(); got != 6 {
		t.Fatalf("%d calls, want 6: a slow database paused the API", got)
	}
	three(s)()
	if got := calls.Load(); got != 6 {
		t.Fatalf("%d calls, want 6: three timeouts of the whole wait must pause the API", got)
	}
	long := core.New(pool, core.Config{Embed: embed, Hints: core.HintConfig{Wait: 10 * time.Second, Total: 2 * time.Second}})
	three(long)()
	three(long)()
	if got := calls.Load(); got != 9 {
		t.Fatalf("%d calls, want 9: a wait longer than the total must pause the API too", got)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A decision replaced after the search for the prompt and before its block is written is not shown.
func TestReplacedBetweenSearchAndBlock(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	old := rememberQ(t, s, alice, "thumbnails are rendered by imgproxy").ID
	const q = "who renders thumbnails, imgproxy?"
	typed(t, s, "b1", bob, "hi")
	if c := typed(t, s, "b0", bob, q); !strings.Contains(c, fmt.Sprintf("- #%d ", old)) {
		t.Fatalf("the search does not find it:\n%s", c)
	}
	var c string
	holding(t, pool, "SELECT 1 FROM sessions WHERE id='b1' FOR UPDATE", func(tx pgx.Tx, waited func()) {
		done := make(chan string, 1)
		go func() {
			r, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: "b1", Actor: bob, Repo: repo, Task: "main", Text: q})
			done <- fmt.Sprint(r.Context, err)
		}()
		waited() // the search is over, the block waits for the session
		rememberQ(t, s, alice, "pictures are resized by a lambda", old)
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		c = <-done
	})
	if strings.Contains(c, "imgproxy") || !strings.Contains(c, "resized by a lambda") {
		t.Fatalf("block:\n%s", c)
	}
}

// A prompt sent again with the same event_id (its answer was lost) gets the same block.
func TestHintsEventRepeated(t *testing.T) {
	s := newSvc(t, core.Config{})
	id := rememberQ(t, s, alice, "thumbnails are rendered by imgproxy").ID
	send := func(event string) api.EventResponse {
		return ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text, e.EventID = "who renders thumbnails, imgproxy?", event })
	}
	a, b := send("e1"), send("e1")
	if !strings.Contains(a.Context, fmt.Sprintf("- #%d ", id)) || a.Duplicate || b.Context != a.Context || !b.Duplicate {
		t.Fatalf("first: %+v\nagain: %+v", a, b)
	}
	if c := send("e2"); strings.Contains(c.Context, hintHead) {
		t.Fatalf("shown twice:\n%s", c.Context)
	}
}

// Secrets leave the text before it is cut and before it goes to the embeddings API, for clients
// that do not remove them themselves too.
func TestSecretsBeforeCut(t *testing.T) {
	pool := testpg.Pool(t)
	hasVector(t, pool)
	a := newEmbedAPI(t, func(*http.Request, string) ([]float64, bool) { return at(0), true })
	s := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: a.URL, APIKey: "k"}})
	const start = "glp" + "at-Zq7"
	secret := start + strings.Repeat("Xy9", 8)
	// decisions are cut at 800 characters, what is embedded at 2000: each cut would go through the secret
	stored := rememberQ(t, s, alice, strings.Repeat("a", 788)+" "+secret)
	reviseQ(t, s, alice, stored.ID, api.ActionEdit, strings.Repeat("b", 788)+" "+secret, strings.Repeat("c", 288)+" "+secret)
	if _, err := s.Search(ctx, "thumbnails "+secret, "", 5); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Search(ctx, strings.Repeat("d", 1988)+" "+secret, "", 5); err != nil {
		t.Fatal(err)
	}
	typed(t, s, "b1", bob, strings.Repeat("e", 1988)+" "+secret)
	if err := s.EmbedPending(ctx); err != nil {
		t.Fatal(err)
	}
	sent := a.sent()
	if len(sent) < 5 {
		t.Fatalf("%d texts sent", len(sent))
	}
	for _, x := range sent {
		if strings.Contains(x, start) {
			t.Errorf("sent to the API: …%s", x[max(0, len(x)-40):])
		}
	}
	h, err := s.History(ctx, stored.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(h); strings.Contains(string(b), start) {
		t.Errorf("stored: %s", b)
	}
}
