//go:build wsbench

// End-to-end latency of pushed news on a local stand: a real `teamx serve` on Postgres, a real
// `teamx inbox --follow` process, 200 questions; plus the hot-path hooks (prompt event,
// precheck) against this build and, when TEAMX_BENCH_BASE_SRC names a checkout of an older
// revision, against that one too. Run:
//
//	TEAMX_BENCH_DB=postgres://user:pw@127.0.0.1:5432/postgres?sslmode=disable \
//	  [TEAMX_BENCH_BASE_SRC=/path/to/old/checkout] go test -tags wsbench -run TestBenchPush -v -timeout 10m ./cmd/teamx
//
// TEAMX_BENCH_DB must be a scratch server: the bench creates and drops databases on it.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/jackc/pgx/v5"
)

const benchN = 200

func TestBenchPush(t *testing.T) {
	admin := os.Getenv("TEAMX_BENCH_DB")
	if admin == "" {
		t.Skip("TEAMX_BENCH_DB is not set")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "teamx")
	benchBuild(t, ".", bin)
	builds := []struct{ name, bin string }{{"this build", bin}}
	if src := os.Getenv("TEAMX_BENCH_BASE_SRC"); src != "" {
		old := filepath.Join(dir, "teamx-base")
		benchBuild(t, filepath.Join(src, "cmd", "teamx"), old)
		builds = append([]struct{ name, bin string }{{"base", old}}, builds...)
	}
	for i, b := range builds {
		dbURL := scratchDB(t, admin, fmt.Sprintf("teamx_wsbench_%d", i))
		base, stop := benchServe(t, b.bin, dbURL)
		home := t.TempDir()
		if b.name == "this build" {
			benchFollow(t, b.bin, base, home)
		}
		benchHooks(t, b.name, base)
		stop()
	}
}

func benchBuild(t *testing.T, pkg, out string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-o", out, ".")
	cmd.Dir = pkg
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, b)
	}
}

func scratchDB(t *testing.T, admin, name string) string {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	if _, err := c.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), admin)
		if err == nil {
			_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
			c.Close(context.Background())
		}
	})
	u, _ := url.Parse(admin)
	u.Path = "/" + name
	return u.String()
}

func benchServe(t *testing.T, bin, dbURL string) (string, func()) {
	t.Helper()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	cmd := exec.Command(bin, "serve", "--addr", addr, "--database-url", dbURL)
	cmd.Env = append(os.Environ(), "TEAMX_EMBED_API_KEY=")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	base := "http://" + addr
	for i := 0; ; i++ {
		if r, err := http.Get(base + "/health"); err == nil && r.StatusCode == 200 {
			r.Body.Close()
			break
		}
		if i > 300 {
			t.Fatal("server did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return base, func() { _ = cmd.Process.Signal(os.Interrupt); _ = cmd.Wait() }
}

func benchPost(t *testing.T, base, path string, in, out any) {
	t.Helper()
	b, _ := json.Marshal(in)
	r, err := http.Post(base+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatalf("%s: HTTP %d", path, r.StatusCode)
	}
	if out != nil {
		_ = json.NewDecoder(r.Body).Decode(out)
	}
}

func pct(d []time.Duration, p float64) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[min(len(s)-1, int(float64(len(s))*p))]
}

func report(t *testing.T, what string, d []time.Duration) {
	t.Logf("%-46s n=%d p50=%7.2fms p90=%7.2fms p99=%7.2fms max=%7.2fms", what, len(d),
		ms(pct(d, .50)), ms(pct(d, .90)), ms(pct(d, .99)), ms(slices.Max(d)))
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// benchFollow: question written -> line printed by a running `teamx inbox --follow`.
func benchFollow(t *testing.T, bin, base, home string) {
	alice := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "h", Agent: "claude"}
	bob := api.Actor{Name: "Bob", Email: "bob@example.com", Host: "h", Agent: "claude"}
	benchPost(t, base, "/v1/events", api.Event{Type: api.SessionStart, SessionID: "bob-1", Actor: bob, Repo: "r", Task: "T-1"}, nil)
	benchPost(t, base, "/v1/events", api.Event{Type: api.SessionStart, SessionID: "alice-1", Actor: alice, Repo: "r", Task: "T-1"}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "inbox", "--follow", "--session", "bob-1")
	cmd.Env = append(os.Environ(), "TEAMX_URL="+base, "TEAMX_USER_NAME=Bob", "TEAMX_USER_EMAIL=bob@example.com",
		"TEAMX_HOST=h", "HOME="+home, "XDG_CONFIG_HOME="+home, "XDG_STATE_HOME="+home, "TEAMX_NOTIFY=0")
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan time.Time, benchN)
	texts := make(chan string, benchN)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- time.Now()
			texts <- sc.Text()
		}
	}()
	time.Sleep(time.Second) // connected, baseline taken
	var fromWrite, fromCommit []time.Duration
	for i := 0; i < benchN; i++ {
		var ar api.AskResponse
		t0 := time.Now()
		benchPost(t, base, "/v1/ask", api.AskRequest{Actor: alice, ToUser: "bob@example.com", Repo: "r", Task: "T-1",
			SessionID: "alice-1", Question: fmt.Sprintf("question %d about the driver", i)}, &ar)
		t1 := time.Now()
		select {
		case at := <-lines:
			txt := <-texts
			if !strings.Contains(txt, fmt.Sprintf("question #%d ", ar.QuestionID)) {
				t.Fatalf("line %q is not question #%d", txt, ar.QuestionID)
			}
			fromWrite = append(fromWrite, at.Sub(t0))
			fromCommit = append(fromCommit, max(at.Sub(t1), 0))
		case <-time.After(10 * time.Second):
			t.Fatalf("no line for question #%d", ar.QuestionID)
		}
	}
	report(t, "follow: POST /v1/ask sent -> line", fromWrite)
	report(t, "follow: POST /v1/ask answered (committed) -> line", fromCommit)
}

// benchHooks: the hot-path requests of UserPromptSubmit (prompt event) and PreToolUse (precheck).
func benchHooks(t *testing.T, name, base string) {
	carol := api.Actor{Name: "Carol", Email: "carol@example.com", Host: "h", Agent: "claude"}
	benchPost(t, base, "/v1/events", api.Event{Type: api.SessionStart, SessionID: "carol-1", Actor: carol, Repo: "r", Task: "T-2"}, nil)
	var prompt, pre []time.Duration
	for i := 0; i < benchN; i++ {
		t0 := time.Now()
		benchPost(t, base, "/v1/events", api.Event{Type: api.Prompt, SessionID: "carol-1", Actor: carol, Repo: "r", Task: "T-2",
			Text: fmt.Sprintf("prompt %d", i)}, nil)
		prompt = append(prompt, time.Since(t0))
		t0 = time.Now()
		benchPost(t, base, "/v1/precheck", api.PrecheckRequest{Session: "carol-1", UserKey: "carol@example.com", Repo: "r",
			Task: "T-2", Paths: []string{"a.go", "b/c.go"}}, nil)
		pre = append(pre, time.Since(t0))
	}
	report(t, name+": hook UserPromptSubmit (POST /v1/events prompt)", prompt)
	report(t, name+": hook PreToolUse (POST /v1/precheck)", pre)
}
