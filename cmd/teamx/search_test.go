package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
)

// teamx search runs in the people-command frame: flags after the words, --json, the friendly
// network error.
func TestSearchCommand(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.Remember(context.Background(), api.RememberRequest{Actor: api.Actor{Name: "Alice",
		Email: "alice@example.com"}, Repo: "github.com/acme/app", Text: "invoices are stored in zebra storage"}); err != nil {
		t.Fatal(err)
	}
	e.as(t, "Bob", "bob@example.com")
	out, err := e.run(t, "search", "zebra", "storage", "--json", "--limit", "3")
	if err != nil {
		t.Fatal(err)
	}
	var r api.SearchResponse
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.Query != "zebra storage" || len(r.Hits) != 1 {
		t.Fatalf("search --json: %v\n%s", err, out)
	}
	out, err = e.run(t, "search", "zebra", "--repo", "github.com/acme/app")
	if err != nil || !strings.Contains(out, "[decision #1] Alice") || !strings.Contains(out, "«zebra»") {
		t.Fatalf("search: %v\n%s", err, out)
	}
	if _, err := e.run(t, "search", "--json"); err == nil || !strings.Contains(err.Error(), "usage: teamx search") {
		t.Fatalf("no words: %v", err)
	}
	var o, ew bytes.Buffer
	x := &cli{c: &client.Client{URL: "http://127.0.0.1:1", HTTP: http.DefaultClient}, cwd: t.TempDir(), out: &o, errw: &ew, now: time.Now}
	if err := x.runCmd(context.Background(), "search", []string{"zebra"}); err == nil || !strings.Contains(err.Error(), "teamx doctor") {
		t.Fatalf("unreachable server: %v", err)
	}
}

// Query values are encoded as values (a ";" or "&" in a task survives), and a search query
// is scrubbed of secrets before it leaves the machine.
func TestQueryValuesEncodedAndScrubbed(t *testing.T) {
	var mu sync.Mutex
	var got []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.Query())
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/now":
			_, _ = w.Write([]byte(`{"sessions":[]}`))
		case "/v1/search":
			_, _ = w.Write([]byte(`{"query":"","hits":[]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice+dev@example.com")
	var o, ew bytes.Buffer
	x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &o, errw: &ew, now: time.Now}
	ctx := context.Background()
	if err := x.runCmd(ctx, "now", []string{"--task", "LFS-1;fix&ship", "--repo", "a b/c"}); err != nil {
		t.Fatal(err)
	}
	if err := x.runCmd(ctx, "inbox", nil); err != nil {
		t.Fatal(err)
	}
	key := "sk-ant-" + strings.Repeat("a1B2", 6)
	if err := x.runCmd(ctx, "search", []string{"token", key}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 || got[0].Get("task") != "LFS-1;fix&ship" || got[0].Get("repo") != "a b/c" {
		t.Fatalf("now query: %v", got)
	}
	if got[1].Get("user") != "alice+dev@example.com" {
		t.Fatalf("inbox query: %v", got[1])
	}
	if q := got[2].Get("q"); strings.Contains(q, key) || !strings.Contains(q, "REDACTED") {
		t.Fatalf("search query sent: %q", q)
	}
}
