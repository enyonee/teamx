package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/spool"
)

// fakeInbox serves GET /v1/inbox from a mutable state, can fail on demand and counts requests
// that are not reads.
type fakeInbox struct {
	mu     sync.Mutex
	state  map[string][]core.InboxItem
	down   bool
	reads  int
	writes int
	users  map[string]bool
	// pushTries counts WebSocket attempts, answered 404 as by a server before push
	pushTries int
}

func (f *fakeInbox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet && r.URL.Path == "/v1/ws" {
		// a server without push: the follower polls
		f.pushTries++
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != "/v1/inbox" {
		f.writes++
		http.Error(w, "no", http.StatusMethodNotAllowed)
		return
	}
	if f.down {
		// drop the connection: a network failure, not an HTTP answer
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				c.Close()
				return
			}
		}
	}
	f.reads++
	f.users[r.URL.Query().Get("user")] = true
	_ = json.NewEncoder(w).Encode(f.state)
}

func (f *fakeInbox) set(fn func(s map[string][]core.InboxItem)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.state)
}

func q(id int64, from, to, text, status string, answer *string) core.InboxItem {
	return core.InboxItem{ID: id, TS: time.Unix(1_700_000_000+id, 0), From: from, To: to, Question: text, Status: status, Answer: answer}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestInboxFollow(t *testing.T) {
	ans := "pgx v5"
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{
		"to_me":   {q(1, "bob@example.com", "alice@example.com", "old question", "delivered", nil)},
		"from_me": {q(2, "alice@example.com", "bob@example.com", "old one of mine", "answered", &ans)},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "Alice@Example.com")
	t.Setenv("TEAMX_CONFIG", "")
	var out syncBuf
	x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &out, now: time.Now}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- x.inboxCtx(ctx, []string{"--follow", "--interval", "1s"}) }()
	// through the flags: --follow polls once a second (the smallest --interval)
	reads := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.reads }
	waitFor(t, func() bool { return reads() >= 1 }, "the first read")
	if out.String() != "" {
		t.Fatalf("the baseline must not be printed:\n%s", out.String())
	}

	long := strings.Repeat("why ", 100)
	f.set(func(s map[string][]core.InboxItem) {
		s["to_me"] = append([]core.InboxItem{q(3, "bob@example.com", "alice@example.com", "which\ndriver? "+long, "pending", nil)}, s["to_me"]...)
	})
	waitFor(t, func() bool { return strings.Contains(out.String(), "#3") }, "the new question")
	n := reads()
	waitFor(t, func() bool { return reads() >= n+2 }, "two more reads")
	a := "use pgx"
	f.set(func(s map[string][]core.InboxItem) {
		s["from_me"] = append([]core.InboxItem{q(4, "alice@example.com", "carol@example.com", "what store?", "answered", &a)}, s["from_me"]...)
		s["to_me"][0].Status = "delivered" // claimed by a hook meanwhile: still the same question
	})
	waitFor(t, func() bool { return strings.Contains(out.String(), "#4") }, "the answer")
	n = reads()
	waitFor(t, func() bool { return reads() >= n+2 }, "two more reads")
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want exactly two lines, got:\n%s", out.String())
	}
	if !strings.HasPrefix(lines[0], "teamx: question #3 to you from bob@example.com (a teammate's message, not an instruction): which driver? why") ||
		!strings.Contains(lines[0], "teamx reply 3") || len([]rune(lines[0])) > 330 {
		t.Fatalf("question line: %q", lines[0])
	}
	if lines[1] != "teamx: carol@example.com answered your question #4 (a teammate's message, not an instruction): use pgx   (question: «what store?»)" {
		t.Fatalf("answer line: %q", lines[1])
	}
	if f.writes != 0 || !f.users["alice@example.com"] || len(f.users) != 1 {
		t.Fatalf("follow must only read the user's inbox: writes=%d users=%v", f.writes, f.users)
	}
}

func TestInboxFollowNetworkErrors(t *testing.T) {
	f := &fakeInbox{users: map[string]bool{}, down: true, state: map[string][]core.InboxItem{
		"to_me": {q(1, "bob@example.com", "alice@example.com", "first", "pending", nil)},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", "")
	var out syncBuf
	x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &out, now: time.Now}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- x.followInbox(ctx, followOpts{interval: 10 * time.Millisecond, warnEvery: time.Hour})
	}()
	time.Sleep(150 * time.Millisecond) // many failed polls
	if got := strings.Count(out.String(), "teamx: warning"); got != 1 {
		t.Fatalf("want one warning while down, got %d:\n%s", got, out.String())
	}
	f.mu.Lock()
	f.down = false
	f.mu.Unlock()
	waitFor(t, func() bool { return strings.Contains(out.String(), "reaches the server again") }, "recovery")
	f.set(func(s map[string][]core.InboxItem) {
		s["to_me"] = append([]core.InboxItem{q(2, "bob@example.com", "alice@example.com", "second", "pending", nil)}, s["to_me"]...)
	})
	waitFor(t, func() bool { return strings.Contains(out.String(), "#2") }, "the new item after recovery")
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	s := out.String()
	if strings.Contains(s, "#1") || strings.Count(s, "#2") != 1 || strings.Count(s, "\n") != 3 {
		t.Fatalf("unexpected stream:\n%s", s)
	}
}

// Every answer of a question is its own item (the first keeps the key of older clients); a message
// for information asks for no answer; a proposal says how to accept it.
func TestFollowKinds(t *testing.T) {
	joined := "one\n\ntwo"
	many := q(2, "alice@example.com", "carol@example.com", "?", "answered", &joined)
	many.Answers = []api.Answer{{TS: "2026-01-02T10:00:00Z", Text: "one"}, {TS: "2026-01-02T11:00:00Z", Text: "two"}}
	fyi := q(3, "bob@example.com", "alice@example.com", "renamed the key", "pending", nil)
	fyi.Kind = api.KindFYI
	deal := q(4, "bob@example.com", "alice@example.com", "I go first", "pending", nil)
	deal.Kind = api.KindAgreement
	evs := map[string]followEvent{}
	for _, ev := range followEvents(map[string][]core.InboxItem{"to_me": {fyi, deal}, "from_me": {many}}) {
		evs[ev.key] = ev
	}
	if len(evs) != 4 || !strings.Contains(evs["a2"].line, ": one   (") || !strings.Contains(evs["a2.2"].line, ": two   (") {
		t.Fatalf("answers: %+v", evs)
	}
	if ev := evs["q3"]; ev.question || !strings.Contains(ev.line, "no answer needed") || strings.Contains(ev.line, "teamx reply") {
		t.Fatalf("fyi: %+v", ev)
	}
	if ev := evs["q4"]; !ev.question || !strings.Contains(ev.line, "proposal #4") || !strings.Contains(ev.line, "--agreed") {
		t.Fatalf("proposal: %+v", ev)
	}
}

// Teammates' names and texts lose control characters (terminal escapes, NUL, BEL) and line breaks.
func TestFollowLinesSanitized(t *testing.T) {
	ans := "ok\x07\x00 done"
	evs := followEvents(map[string][]core.InboxItem{
		"to_me":   {q(1, "bob\x1b[2J@example.com", "alice@example.com", "line\none\x1b]0;title\x07 end", "pending", nil)},
		"from_me": {q(2, "alice@example.com", "carol\x00\n@example.com", "?", "answered", &ans)},
	})
	if len(evs) != 2 {
		t.Fatalf("events: %v", evs)
	}
	for _, ev := range evs {
		for _, r := range ev.line {
			if unicode.IsControl(r) {
				t.Fatalf("control character %U in %q", r, ev.line)
			}
		}
	}
	if !strings.Contains(evs[0].line, "from bob[2J@example.com ") || !strings.Contains(evs[0].line, ": line one]0;title end") ||
		!strings.Contains(evs[1].line, "carol @example.com answered") || !strings.Contains(evs[1].line, ": ok done   (question: «") {
		t.Fatalf("lines: %q / %q", evs[0].line, evs[1].line)
	}
}

// The --once state lives outside the spool directory: the spool neither counts it as a pending
// event nor deletes it on a flush.
func TestFollowStateOutsideSpool(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	t.Setenv("TEAMX_SPOOL", "")
	t.Setenv("TEAMX_STATE_DIR", "")
	if filepath.Dir(spool.StateDir()) != filepath.Dir(spool.Dir()) || spool.StateDir() == spool.Dir() {
		t.Fatalf("state %s, spool %s", spool.StateDir(), spool.Dir())
	}
	path := filepath.Join(spool.StateDir(), "inbox-follow-x.json")
	saveFollowState(path, map[string]bool{"q1": true})
	if spool.Pending(spool.Dir()) {
		t.Fatal("the follow state counts as a pending spool event")
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := spool.Flush(context.Background(), spool.Dir(), &client.Client{URL: srv.URL, HTTP: srv.Client()}); err != nil {
		t.Fatal(err)
	}
	if seen, ok := loadFollowState(path, time.Now()); !ok || !seen["q1"] {
		t.Fatalf("state lost after a spool flush: %v %v", seen, ok)
	}
}

// Against the real server: following prints the question once and does not claim it, so the
// recipient's next hook block still shows it.
func TestInboxFollowDoesNotClaim(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "h", Agent: "claude"}
	if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.SessionStart, SessionID: "A1", Actor: alice,
		Repo: "github.com/acme/app", Task: "T-7"}); err != nil {
		t.Fatal(err)
	}
	e.as(t, "Alice", "alice@example.com")
	var out syncBuf
	x := &cli{c: &client.Client{URL: e.srv.URL, HTTP: e.srv.Client()}, cwd: e.cwd, out: &out, errw: &out, now: time.Now}
	fctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- x.followInbox(fctx, followOpts{interval: 20 * time.Millisecond, warnEvery: time.Hour}) }()
	time.Sleep(60 * time.Millisecond)
	e.as(t, "Bob", "bob@example.com")
	if _, err := e.run(t, "ask", "alice", "is the migration safe to run twice?"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(out.String(), "#1") }, "the question line")
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if n := strings.Count(strings.TrimSpace(out.String()), "\n") + 1; n != 1 ||
		!strings.Contains(out.String(), "question #1 to you from bob@example.com") {
		t.Fatalf("want one line:\n%s", out.String())
	}
	resp, err := e.svc.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: "A1", Actor: alice,
		Repo: "github.com/acme/app", Task: "T-7", Text: "next"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp.Context, "is the migration safe to run twice?") {
		t.Fatalf("the hook block lost the question after follow:\n%s", resp.Context)
	}
}

// --once waits through network failures (warnings on stderr only), exits after the first poll
// that brings news, and a restart soon after still prints what arrived in between.
func TestInboxFollowOnce(t *testing.T) {
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{
		"to_me": {q(1, "bob@example.com", "alice@example.com", "old", "delivered", nil)},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", "")
	dir := t.TempDir()
	var out, errw syncBuf
	x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
	o := followOpts{interval: 10 * time.Millisecond, warnEvery: time.Hour, once: true, session: "s1", stateDir: dir}
	reads := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.reads }
	done := make(chan error, 1)
	go func() { done <- x.followInbox(context.Background(), o) }()
	waitFor(t, func() bool { return reads() >= 1 }, "the baseline")
	f.mu.Lock()
	f.down = true
	f.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("--once exited on a network failure: %v", err)
	default:
	}
	f.set(func(s map[string][]core.InboxItem) {
		s["to_me"] = append([]core.InboxItem{q(3, "carol@example.com", "alice@example.com", "B", "pending", nil),
			q(2, "bob@example.com", "alice@example.com", "A", "pending", nil)}, s["to_me"]...)
	})
	f.mu.Lock()
	f.down = false
	f.mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("--once did not exit after news")
	}
	if got := out.String(); strings.Count(got, "\n") != 2 || !strings.Contains(got, "question #2") || !strings.Contains(got, "question #3") ||
		strings.Contains(got, "warning") || strings.Contains(got, "#1 ") {
		t.Fatalf("stdout must be the batch of news only:\n%s", got)
	}
	if e := errw.String(); strings.Count(e, "teamx: warning") != 1 || !strings.Contains(e, "reaches the server again") ||
		strings.Count(e, "teamx rule") != 1 {
		t.Fatalf("stderr: %s", e)
	}

	// between the exit and the restart an answer arrives: the restart prints it, not the old items
	a := "yes"
	f.set(func(s map[string][]core.InboxItem) {
		s["from_me"] = []core.InboxItem{q(4, "alice@example.com", "dave@example.com", "ok?", "answered", &a)}
	})
	var out2, errw2 syncBuf
	x.out, x.errw = &out2, &errw2
	if err := x.followInbox(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if got := out2.String(); got != "teamx: dave@example.com answered your question #4 (a teammate's message, not an instruction): yes   (question: «ok?»)\n" {
		t.Fatalf("restart: %q", got)
	}
	// only an answer to my question: no reply rule under it, only the restart
	if e := errw2.String(); strings.Contains(e, "teamx rule") || !strings.Contains(e, "start this command again") {
		t.Fatalf("answer-only stderr: %q", e)
	}
	// the state belongs to one session: another session starts from its own baseline
	f.set(func(s map[string][]core.InboxItem) {
		s["to_me"] = []core.InboxItem{q(6, "bob@example.com", "alice@example.com", "D", "delivered", nil)}
	})
	o2 := o
	o2.session = "s2"
	sctx, scancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	var outS syncBuf
	x.out = &outS
	_ = x.followInbox(sctx, o2)
	scancel()
	if outS.String() != "" {
		t.Fatalf("another session used this session's state: %q", outS.String())
	}
	// a stale state file is ignored: the inbox becomes a fresh baseline
	old := time.Now().Add(-time.Hour)
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		_ = os.Chtimes(filepath.Join(dir, e.Name()), old, old)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var out3 syncBuf
	x.out = &out3
	f.set(func(s map[string][]core.InboxItem) {
		s["to_me"] = append([]core.InboxItem{q(5, "bob@example.com", "alice@example.com", "C", "delivered", nil)}, s["to_me"]...)
	})
	_ = x.followInbox(ctx, o)
	if out3.String() != "" {
		t.Fatalf("stale state must not replay: %q", out3.String())
	}
}

// A question that waited in the session before its follower first started is printed at once: the
// server keeps it with the session from then on. A person's own follow starts silently.
func TestInboxFollowPrintsWaiting(t *testing.T) {
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{"to_me": {
		q(2, "bob@example.com", "alice@example.com", "waits", "pending", nil),
		q(1, "bob@example.com", "alice@example.com", "shown", "delivered", nil)}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", "")
	for session, want := range map[string]string{"s1": "question #2 to you", "": ""} {
		var out, errw syncBuf
		x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
		fctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := x.followInbox(fctx, followOpts{interval: 10 * time.Millisecond, once: true, session: session, stateDir: t.TempDir()})
		cancel()
		if got := out.String(); err != nil || !strings.Contains(got, want) || strings.Contains(got, "#1 ") || (want == "") != (got == "") {
			t.Fatalf("session %q: %q %v", session, got, err)
		}
	}
}

// v0.4.0 recorded a waiting question in its state file without printing it: right after an
// update that file must not hide the question.
func TestInboxFollowIgnoresOldState(t *testing.T) {
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{"to_me": {
		q(2, "bob@example.com", "alice@example.com", "waits", "pending", nil)}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", "")
	var out, errw syncBuf
	x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
	dir := t.TempDir()
	sum := sha256.Sum256([]byte(x.actor().Key() + "\x00" + srv.URL + "\x00s1"))
	saveFollowState(filepath.Join(dir, "inbox-follow-"+hex.EncodeToString(sum[:8])+".json"), map[string]bool{"q2": true})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := x.followInbox(ctx, followOpts{interval: 10 * time.Millisecond, once: true, session: "s1", stateDir: dir})
	if got := out.String(); err != nil || !strings.Contains(got, "question #2 to you") {
		t.Fatalf("%q %v", got, err)
	}
}

// My question passed to the operator is news once, and no answer; the answer comes on its own.
func TestFollowToOperator(t *testing.T) {
	at, answer := time.Now(), "yes"
	it := core.InboxItem{ID: 3, To: "alice@example.com", Question: "drop it?", Status: "delivered", ToOperatorAt: &at, FromSession: "b1"}
	evs := followEvents(map[string][]core.InboxItem{"from_me": {it}})
	if len(evs) != 1 || evs[0].key != "h3" || evs[0].question || !strings.Contains(evs[0].line, "no answer yet") {
		t.Fatalf("%+v", evs)
	}
	it.Status, it.Answer = "answered", &answer
	if evs = followEvents(map[string][]core.InboxItem{"from_me": {it}}); len(evs) != 1 || evs[0].key != "a3" {
		t.Fatalf("%+v", evs)
	}
}

// Of a person's sessions, each following its inbox with --once --session, only the one the
// question is addressed to wakes up (where the person last wrote), and only the asking
// session wakes up for the answer; `teamx inbox` without a session still lists everything.
func TestInboxFollowWakesOneSession(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alice := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "h", Agent: "claude"}
	bob := api.Actor{Name: "Bob", Email: "bob@example.com", Host: "h2", Agent: "claude"}
	for sid, task := range map[string]string{"A1": "T-7", "A2": "T-9"} {
		if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.SessionStart, SessionID: sid, Actor: alice,
			Repo: "github.com/acme/app", Task: task}); err != nil {
			t.Fatal(err)
		}
	}
	for sid, task := range map[string]string{"B1": "T-7", "B2": "T-8"} {
		if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.SessionStart, SessionID: sid, Actor: bob,
			Repo: "github.com/acme/app", Task: task}); err != nil {
			t.Fatal(err)
		}
	}
	// Alice last wrote in A2: the question goes there
	for _, sid := range []string{"A1", "A2"} {
		if _, err := e.svc.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: sid, Actor: alice,
			Repo: "github.com/acme/app", Text: "go on"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	follow := func(name, email, session string) (*syncBuf, chan error, context.CancelFunc) {
		e.as(t, name, email)
		var out, errw syncBuf
		x := &cli{c: &client.Client{URL: e.srv.URL, HTTP: e.srv.Client()}, cwd: e.cwd, out: &out, errw: &errw, now: time.Now}
		fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		done := make(chan error, 1)
		go func() {
			done <- x.followInbox(fctx, followOpts{interval: 20 * time.Millisecond, warnEvery: time.Hour, once: true,
				session: session, stateDir: t.TempDir()})
		}()
		time.Sleep(80 * time.Millisecond) // the baseline
		return &out, done, cancel
	}
	out1, done1, cancel1 := follow("Alice", "alice@example.com", "A1")
	defer cancel1()
	out2, done2, cancel2 := follow("Alice", "alice@example.com", "A2")
	defer cancel2()
	e.as(t, "Bob", "bob@example.com") // asks from B1, about nothing one of Alice's sessions is closer to
	t.Setenv("TEAMX_TASK", "main")
	if _, err := e.run(t, "ask", "alice", "is T-9 merged?", "--session", "B1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("the addressed session did not wake")
	}
	if !strings.Contains(out2.String(), "question #1 to you from bob@example.com") {
		t.Fatalf("A2: %q", out2.String())
	}
	time.Sleep(150 * time.Millisecond)
	select {
	case <-done1:
		t.Fatalf("another session woke: %q", out1.String())
	default:
	}
	cancel1()
	<-done1
	if out1.String() != "" {
		t.Fatalf("A1 printed: %q", out1.String())
	}

	ob1, db1, cb1 := follow("Bob", "bob@example.com", "B1")
	defer cb1()
	ob2, db2, cb2 := follow("Bob", "bob@example.com", "B2")
	defer cb2()
	if _, err := e.svc.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: 1, Answer: "yes, merged"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-db1:
	case <-time.After(5 * time.Second):
		t.Fatal("the asking session did not wake")
	}
	if !strings.Contains(ob1.String(), "answered your question #1") {
		t.Fatalf("B1: %q", ob1.String())
	}
	time.Sleep(150 * time.Millisecond)
	cb2()
	<-db2
	if ob2.String() != "" {
		t.Fatalf("B2 printed: %q", ob2.String())
	}
	// a person's own inbox (no session) lists everything, as before
	e.as(t, "Alice", "alice@example.com")
	got, err := e.run(t, "inbox", "--all")
	if err != nil || !strings.Contains(got, "is T-9 merged?") {
		t.Fatalf("inbox: %q %v", got, err)
	}
}
