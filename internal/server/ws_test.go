package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	wsAlice = api.Actor{Name: "Alice", Email: "alice@example.com", Host: "a", Agent: "claude"}
	wsBob   = api.Actor{Name: "Bob", Email: "bob@example.com", Host: "b", Agent: "claude"}
)

// twin opens a second pool on the schema of pool: a second server process on the same database.
func twin(t *testing.T, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	var schema string
	if err := pool.QueryRow(context.Background(), "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func newTestServer(t *testing.T, pool *pgxpool.Pool) (*httptest.Server, *core.Service) {
	t.Helper()
	svc := core.New(pool, core.Config{})
	srv := httptest.NewServer(Handler(svc, pool.Ping, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(srv.Close)
	return srv, svc
}

func postJSON(t *testing.T, base, path string, in, out any) {
	t.Helper()
	b, _ := json.Marshal(in)
	resp, err := http.Post(base+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}

func dialWS(t *testing.T, base, query string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/v1/ws?"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(64 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func readFrame(t *testing.T, c *websocket.Conn, within time.Duration) core.PushFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var f core.PushFrame
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func start(t *testing.T, base, sid string, a api.Actor, repo, task string) {
	t.Helper()
	postJSON(t, base, "/v1/events", api.Event{Type: api.SessionStart, SessionID: sid, Actor: a, Repo: repo, Task: task}, nil)
}

// A question asked through one server process reaches the addressee session's WebSocket held
// by another one, and its answer the asking session's: delivery between pods via LISTEN/NOTIFY.
func TestPushAcrossServers(t *testing.T) {
	pool := testpg.Pool(t)
	a, _ := newTestServer(t, pool)
	b, _ := newTestServer(t, twin(t, pool))
	start(t, a.URL, "alice-1", wsAlice, "r", "T-1")
	start(t, a.URL, "bob-1", wsBob, "r", "T-1")
	start(t, a.URL, "bob-2", wsBob, "other", "")
	// Bob last wrote in bob-1: the question goes there
	postJSON(t, a.URL, "/v1/events", api.Event{Type: api.Prompt, SessionID: "bob-1", Actor: wsBob, Repo: "r", Text: "go"}, nil)

	bob1 := dialWS(t, a.URL, "user=Bob@example.com&session=bob-1")
	bob2 := dialWS(t, a.URL, "user=bob@example.com&session=bob-2")
	bobAll := dialWS(t, a.URL, "user=bob@example.com")
	alice := dialWS(t, a.URL, "user=alice@example.com&session=alice-1")
	for _, c := range []*websocket.Conn{bob1, bob2, bobAll, alice} {
		if f := readFrame(t, c, 5*time.Second); !f.Snapshot || f.Type != "inbox" {
			t.Fatalf("first frame must be the snapshot: %+v", f)
		}
	}
	var ar api.AskResponse
	t0 := time.Now()
	postJSON(t, b.URL, "/v1/ask", api.AskRequest{Actor: wsAlice, ToUser: "bob@example.com", Question: "which driver?",
		Repo: "r", Task: "T-1", SessionID: "alice-1"}, &ar)
	f := readFrame(t, bob1, 3*time.Second)
	if f.Snapshot || len(f.ToMe) != 1 || f.ToMe[0].ID != ar.QuestionID || f.ToMe[0].Question != "which driver?" ||
		f.ToMe[0].TargetSession != "bob-1" {
		t.Fatalf("bob-1 frame: %+v", f)
	}
	t.Logf("ask -> frame on the other server: %s", time.Since(t0))
	if f := readFrame(t, bobAll, 3*time.Second); len(f.ToMe) != 1 || f.ToMe[0].ID != ar.QuestionID {
		t.Fatalf("person-wide frame: %+v", f)
	}
	// the other session of bob is not woken
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	if _, _, err := bob2.Read(ctx); err == nil {
		t.Fatal("bob-2 must not get a question addressed to bob-1")
	}
	cancel()
	postJSON(t, a.URL, "/v1/reply", api.ReplyRequest{Actor: wsBob, QuestionID: ar.QuestionID, Answer: "pgx"}, nil)
	// alice first hears of her own question (from_me, unanswered), then of the answer
	if f = readFrame(t, alice, 3*time.Second); len(f.FromMe) != 1 || f.FromMe[0].Answer != nil {
		t.Fatalf("alice's own question: %+v", f)
	}
	f = readFrame(t, alice, 3*time.Second)
	if len(f.FromMe) != 1 || f.FromMe[0].Answer == nil || *f.FromMe[0].Answer != "pgx" {
		t.Fatalf("alice frame: %+v", f)
	}
}

// A follower that reconnects gets what it missed in the snapshot; a feed watcher the events
// after last_id; the listener survives the loss of its connection.
func TestPushCatchUpAndListenerReconnect(t *testing.T) {
	pool := testpg.Pool(t)
	a, svc := newTestServer(t, pool)
	start(t, a.URL, "alice-1", wsAlice, "r", "")
	start(t, a.URL, "bob-1", wsBob, "r", "")
	c := dialWS(t, a.URL, "user=bob@example.com&session=bob-1")
	readFrame(t, c, 5*time.Second)
	c.CloseNow()
	var ar api.AskResponse
	postJSON(t, a.URL, "/v1/ask", api.AskRequest{Actor: wsAlice, ToUser: "bob@example.com", Question: "missed?", Repo: "r"}, &ar)
	c = dialWS(t, a.URL, "user=bob@example.com&session=bob-1")
	if f := readFrame(t, c, 5*time.Second); !f.Snapshot || len(f.ToMe) != 1 || f.ToMe[0].ID != ar.QuestionID {
		t.Fatalf("snapshot after reconnect: %+v", f)
	}

	// feed: the events after last_id, then live ones
	var last int64
	if err := pool.QueryRow(context.Background(), "SELECT max(id) FROM events").Scan(&last); err != nil {
		t.Fatal(err)
	}
	postJSON(t, a.URL, "/v1/remember", api.RememberRequest{Actor: wsAlice, Repo: "r", Text: "use pgx v5"}, nil)
	waitHorizon(t, svc, "r", last)
	w := dialWS(t, a.URL, "topics=feed&repo=r&last_id="+itoa(last))
	fctx, fcancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, b, err := w.Read(fctx)
	fcancel()
	if err != nil {
		t.Fatalf("feed catch-up: %v\n%s", err, horizonDiag(pool, last))
	}
	var f core.PushFrame
	if json.Unmarshal(b, &f) != nil || f.Type != "feed" || len(f.Events) != 1 || !strings.Contains(f.Events[0].Text, "use pgx v5") {
		t.Fatalf("feed catch-up: %s", b)
	}

	// the listening connection dies: the hub reconnects, every subscriber catches up, and
	// news flows again
	if _, err := pool.Exec(context.Background(),
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name='teamx-listen' AND pid<>pg_backend_pid()"); err != nil {
		t.Fatal(err)
	}
	if f := readFrame(t, c, 5*time.Second); !f.Snapshot {
		t.Fatalf("resync after the listener reconnects: %+v", f)
	}
	postJSON(t, a.URL, "/v1/ask", api.AskRequest{Actor: wsAlice, ToUser: "bob@example.com", Question: "after?", Repo: "r"}, &ar)
	for {
		f := readFrame(t, c, 5*time.Second)
		if f.Snapshot {
			continue // a resync of another test's listener kill
		}
		if len(f.ToMe) != 1 || f.ToMe[0].ID != ar.QuestionID {
			t.Fatalf("after reconnect: %+v", f)
		}
		break
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// A client that does not read is dropped; the server stays usable.
func TestPushSlowClient(t *testing.T) {
	oldQ, oldW := wsSendQueue, wsWriteWait
	wsSendQueue, wsWriteWait = 8, time.Second
	t.Cleanup(func() { wsSendQueue, wsWriteWait = oldQ, oldW })
	pool := testpg.Pool(t)
	a, _ := newTestServer(t, pool)
	c := dialWS(t, a.URL, "topics=feed")
	if _, err := pool.Exec(context.Background(), `INSERT INTO events(session_id,user_key,user_name,repo,task,kind,text,meta)
		SELECT '', 'x', 'x', 'r', '', 'turn', repeat('a', 16000), '{}' FROM generate_series(1, 2000)`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // not reading meanwhile
	n, deadline := 0, time.Now().Add(10*time.Second)
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		_, _, err := c.Read(ctx)
		cancel()
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatal("a client that does not keep up must be dropped")
			}
			break
		}
		n++
	}
	if n >= 2000 {
		t.Fatalf("got all %d frames: the slow client was not dropped", n)
	}
	t.Logf("slow client dropped after %d of 2000 frames", n)
	// a fresh subscriber is served
	d := dialWS(t, a.URL, "user=alice@example.com")
	if f := readFrame(t, d, 5*time.Second); !f.Snapshot {
		t.Fatalf("%+v", f)
	}
}

// A session of another person is refused with a close status; an inbox needs a user.
func TestPushRefusals(t *testing.T) {
	pool := testpg.Pool(t)
	a, _ := newTestServer(t, pool)
	start(t, a.URL, "bob-1", wsBob, "r", "")
	c := dialWS(t, a.URL, "user=alice@example.com&session=bob-1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("want a policy close, got %v", err)
	}
	resp, err := http.Get(a.URL + "/v1/ws?topics=inbox")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no user: %d", resp.StatusCode)
	}
}

// A feed catch-up that meets an event hidden by an older transaction elsewhere in the cluster
// (the feed horizon) waits for it: its notification came before the watcher subscribed, so
// nothing else would deliver it.
func TestPushFeedCatchUpWaitsForHorizon(t *testing.T) {
	pool := testpg.Pool(t)
	a, svc := newTestServer(t, pool)
	start(t, a.URL, "alice-h", wsAlice, "rh", "")
	var last int64
	if err := pool.QueryRow(context.Background(), "SELECT max(id) FROM events").Scan(&last); err != nil {
		t.Fatal(err)
	}
	older, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer older.Rollback(context.Background())
	if _, err := older.Exec(context.Background(), "SELECT pg_current_xact_id()"); err != nil { // assigns an xid
		t.Fatal(err)
	}
	postJSON(t, a.URL, "/v1/remember", api.RememberRequest{Actor: wsAlice, Repo: "rh", Text: "behind the horizon"}, nil)
	w := dialWS(t, a.URL, "topics=feed&repo=rh&last_id="+itoa(last))
	time.Sleep(300 * time.Millisecond)
	if err := older.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitHorizon(t, svc, "rh", last)
	if f := readFrame(t, w, 5*time.Second); f.Type != "feed" || len(f.Events) != 1 || !strings.Contains(f.Events[0].Text, "behind the horizon") {
		t.Fatalf("feed catch-up: %+v", f)
	}
}

// waitHorizon waits until the feed lists the events after last: the other packages' tests run on
// the same Postgres, and any older write transaction of theirs holds the events back.
func waitHorizon(t *testing.T, svc *core.Service, repo string, last int64) {
	t.Helper()
	for end := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		hidden, err := svc.FeedHidden(context.Background(), repo, last)
		if err != nil {
			t.Fatal(err)
		}
		if !hidden {
			return
		}
		if time.Now().After(end) {
			t.Fatal("a write transaction holds the feed back for a minute")
		}
	}
}

// commitAt commits tx right before the n-th check for hidden events.
type commitAt struct {
	mu sync.Mutex
	n  int
	tx pgx.Tx
}

func (c *commitAt) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(d.SQL, "SELECT EXISTS (SELECT 1 FROM events") {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.n--; c.n == 0 {
			_ = c.tx.Commit(context.Background())
		}
	}
	return ctx
}
func (*commitAt) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A catch-up loses no hidden event, whether it becomes visible just as the catch-up looks or only
// after many looks (a client whose connection closes meanwhile comes back with its last_id).
func TestPushFeedCatchUpLosesNothing(t *testing.T) {
	for _, n := range []int{1, 105} {
		pool := testpg.Pool(t)
		older, err := pool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		c := &commitAt{n: n, tx: older}
		defer func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			_ = older.Rollback(context.Background())
		}()
		if _, err := older.Exec(context.Background(), "SELECT pg_current_xact_id()"); err != nil {
			t.Fatal(err)
		}
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = c
		traced, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(traced.Close)
		a, _ := newTestServer(t, traced)
		postJSON(t, a.URL, "/v1/remember", api.RememberRequest{Actor: wsAlice, Repo: "rh", Text: "behind the horizon"}, nil)
		var f core.PushFrame
		for end := time.Now().Add(20 * time.Second); f.Type == ""; {
			w := dialWS(t, a.URL, "topics=feed&repo=rh&last_id=0")
			ctx, cancel := context.WithDeadline(context.Background(), end)
			_, b, err := w.Read(ctx)
			cancel()
			if time.Now().After(end) {
				t.Fatalf("visible at look %d: the event is lost\n%s", n, horizonDiag(pool, 0))
			}
			if err == nil {
				_ = json.Unmarshal(b, &f)
			}
		}
		if len(f.Events) != 1 || !strings.Contains(f.Events[0].Text, "behind the horizon") {
			t.Fatalf("%+v", f)
		}
	}
}

// horizonDiag describes why the feed may hold events back: the events after last with their
// transactions, the snapshot horizon and the write transactions that run in the cluster.
func horizonDiag(pool *pgxpool.Pool, last int64) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out strings.Builder
	var horizon string
	_ = pool.QueryRow(ctx, "SELECT pg_snapshot_xmin(pg_current_snapshot())::text").Scan(&horizon)
	fmt.Fprintf(&out, "horizon %s\n", horizon)
	if rows, err := pool.Query(ctx, "SELECT id, tx::text, kind, repo FROM events WHERE id > $1 ORDER BY id", last); err == nil {
		for rows.Next() {
			var id int64
			var tx, kind, repo string
			_ = rows.Scan(&id, &tx, &kind, &repo)
			fmt.Fprintf(&out, "event %d tx %s %s %s\n", id, tx, kind, repo)
		}
		rows.Close()
	}
	if rows, err := pool.Query(ctx, `SELECT pid, backend_xid::text, COALESCE(application_name,''), COALESCE(state,''),
		COALESCE(extract(epoch FROM now()-xact_start)::text,''), left(regexp_replace(query, '\s+', ' ', 'g'), 160)
		FROM pg_stat_activity WHERE backend_xid IS NOT NULL ORDER BY xact_start`); err == nil {
		for rows.Next() {
			var pid int
			var xid, app, state, age, q string
			_ = rows.Scan(&pid, &xid, &app, &state, &age, &q)
			fmt.Fprintf(&out, "xact pid %d xid %s app %q %s %ss: %s\n", pid, xid, app, state, age, q)
		}
		rows.Close()
	}
	return out.String()
}
