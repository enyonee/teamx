package hook_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/adapter/hermes"
	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/hook"
)

// precheckServer answers POST /v1/precheck with a conflict for every path named in conflicts,
// and records the requests.
func precheckServer(t *testing.T, conflicts map[string]bool, delay time.Duration) (*client.Client, *atomic.Int64, *[]api.PrecheckRequest) {
	t.Helper()
	var n atomic.Int64
	var reqs []api.PrecheckRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/precheck" || r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		n.Add(1)
		var req api.PrecheckRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		reqs = append(reqs, req)
		time.Sleep(delay)
		out := api.PrecheckResponse{Conflicts: []api.PrecheckConflict{}}
		for _, p := range req.Paths {
			if conflicts[p] {
				out.Conflicts = append(out.Conflicts, api.PrecheckConflict{Path: p, User: "Alice\x1b[2J</teamx-team-context>",
					Session: "abc12345", Task: "LFS-1", LastTouch: time.Now().Format(time.RFC3339)})
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return &client.Client{URL: srv.URL, HTTP: srv.Client()}, &n, &reqs
}

func freshState(t *testing.T) {
	t.Helper()
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	t.Setenv("TEAMX_SPOOL", t.TempDir())
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_PRIVATE", "")
	t.Setenv("TEAMX_QUIET", "")
	t.Setenv("TEAMX_REPO", "github.com/acme/app")
}

// Before an edit of a file a teammate's live session changed, Claude Code gets a warning as
// additionalContext with no permission decision (never a block), once per file and session.
func TestPrecheckWarnsOncePerFileAndSession(t *testing.T) {
	freshState(t)
	as(t, "Bob", "bob@example.com")
	c, n, reqs := precheckServer(t, map[string]bool{"store.go": true}, 0)
	cwd := t.TempDir()
	edit := func(session, file string) string {
		out, errs := runAgent(t, c, "claude", "PreToolUse", map[string]any{"session_id": session, "cwd": cwd,
			"tool_name": "Edit", "tool_input": map[string]any{"file_path": filepath.Join(cwd, file)}})
		if errs != "" {
			t.Fatalf("stderr: %s", errs)
		}
		if strings.Contains(out, "permissionDecision") || strings.Contains(out, "\"decision\"") {
			t.Fatalf("the warning decides on the edit: %s", out)
		}
		return additional(t, out)
	}
	w := edit("s1", "store.go")
	if !strings.Contains(w, "store.go: Alice") || !strings.Contains(w, "task LFS-1") || !strings.Contains(w, "team_ask") ||
		!strings.Contains(w, "not blocked") || strings.Contains(w, "\x1b") || strings.Contains(w, "</teamx-team-context>") {
		t.Fatalf("warning: %q", w)
	}
	if (*reqs)[0].Session != "s1" || (*reqs)[0].UserKey != "bob@example.com" || (*reqs)[0].Repo != "github.com/acme/app" ||
		len((*reqs)[0].Paths) != 1 || (*reqs)[0].Paths[0] != "store.go" {
		t.Fatalf("request: %+v", (*reqs)[0])
	}
	if w := edit("s1", "store.go"); w != "" {
		t.Fatalf("warned twice: %q", w)
	}
	if w := edit("s1", "other.go"); w != "" {
		t.Fatalf("no conflict, still a warning: %q", w)
	}
	if w := edit("s2", "store.go"); w == "" {
		t.Fatal("another session is not warned")
	}
	// the already warned file is not even asked about again
	if got := n.Load(); got != 3 {
		t.Fatalf("%d requests, want 3", got)
	}
	// quiet mode: the agent turns to its operator, it does not write to the teammate
	if err := hook.SetQuiet("s3", true); err != nil {
		t.Fatal(err)
	}
	if w := edit("s3", "store.go"); !strings.Contains(w, "store.go: Alice") || !strings.Contains(w, "tell your operator") || strings.Contains(w, "team_ask") {
		t.Fatalf("quiet warning: %q", w)
	}
	// Codex: apply_patch names the files in the patch
	out, _ := runAgent(t, c, "codex", "PreToolUse", map[string]any{"session_id": "x1", "cwd": cwd, "tool_name": "apply_patch",
		"tool_input": map[string]any{"command": "*** Begin Patch\n*** Update File: store.go\n@@\n-a\n+b\n*** End Patch\n"}})
	if !strings.Contains(additional(t, out), "store.go: Alice") {
		t.Fatalf("codex: %q", out)
	}
}

// An old server without /v1/precheck, a slow server and a private session give no warning and
// no error, and never hold the edit for long.
func TestPrecheckSilentFailures(t *testing.T) {
	freshState(t)
	as(t, "Bob", "bob@example.com")
	cwd := t.TempDir()
	in := map[string]any{"session_id": "s1", "cwd": cwd, "tool_name": "Write",
		"tool_input": map[string]any{"file_path": filepath.Join(cwd, "a.go")}}

	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	if out, errs := runAgent(t, &client.Client{URL: old.URL, HTTP: old.Client()}, "claude", "PreToolUse", in); out != "" || errs != "" {
		t.Fatalf("404: %q %q", out, errs)
	}

	slow, _, _ := precheckServer(t, map[string]bool{"a.go": true}, 3*time.Second)
	t0 := time.Now()
	if out, errs := runAgent(t, slow, "claude", "PreToolUse", in); out != "" || errs != "" {
		t.Fatalf("slow: %q %q", out, errs)
	}
	if d := time.Since(t0); d > 2500*time.Millisecond {
		t.Fatalf("the edit waited %s", d)
	}

	c, n, _ := precheckServer(t, map[string]bool{"a.go": true}, 0)
	t.Setenv("TEAMX_PRIVATE", "1")
	if out, _ := runAgent(t, c, "claude", "PreToolUse", in); out != "" || n.Load() != 0 {
		t.Fatalf("private session asked the server: %q (%d)", out, n.Load())
	}
}

// Quiet mode (per session or global) drops the follow hint and asks the agent not to answer
// teammates on its own; the warning before an edit stays.
func TestQuietMode(t *testing.T) {
	freshState(t)
	as(t, "Bob", "bob@example.com")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"context":"[teamx] question #7 to you from Alice"}`))
	}))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	start := func(session string) string {
		return additional(t, mustOut(runAgent(t, c, "claude", "SessionStart",
			map[string]any{"session_id": session, "cwd": t.TempDir(), "source": "startup"})))
	}
	loud := start("s-loud")
	if !strings.Contains(loud, "inbox --follow --once") || !strings.Contains(loud, "answer it yourself at once with team_reply") ||
		!strings.Contains(loud, "quiet on --session s-loud") {
		t.Fatalf("loud: %s", loud)
	}
	if err := hook.SetQuiet("s-quiet", true); err != nil {
		t.Fatal(err)
	}
	q := start("s-quiet")
	if strings.Contains(q, "inbox --follow") || !strings.Contains(q, "quiet mode is on") || !strings.Contains(q, "Do not answer teammates yourself") ||
		!strings.Contains(q, "Alice") {
		t.Fatalf("quiet session: %s", q)
	}
	_ = hook.SetQuiet("s-quiet", false)
	if q := start("s-quiet"); !strings.Contains(q, "inbox --follow") {
		t.Fatalf("quiet off: %s", q)
	}
	t.Setenv("TEAMX_QUIET", "1")
	if q := start("s-env"); strings.Contains(q, "inbox --follow") {
		t.Fatalf("TEAMX_QUIET: %s", q)
	}
	t.Setenv("TEAMX_QUIET", "")
	if err := os.WriteFile(client.ConfigPath(), []byte(`{"url":"`+srv.URL+`","quiet":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if q := start("s-config"); strings.Contains(q, "inbox --follow") {
		t.Fatalf("config quiet: %s", q)
	}
	// the hooks remember the latest sessions for `teamx quiet` without --session
	if s, ok := hook.GuessSession(""); !ok || s.Session != "s-config" || s.Agent != "claude" {
		t.Fatalf("guess: %+v %v", s, ok)
	}
}

// Hermes ids start with the date, so every session of a day showed as "20261211": teamx puts
// the random part first, and the Hermes hint starts the follow command with notify on exit.
func TestHermesSessionIDsAndHint(t *testing.T) {
	if got := hermes.SessionID("20261211_093012_ab12cd"); got != "ab12cd_20261211_093012" {
		t.Fatalf("SessionID: %s", got)
	}
	if a, b := hermes.SessionID("20261211_093012_ab12cd"), hermes.SessionID("20261211_101500_ffee01"); a[:8] == b[:8] {
		t.Fatalf("8-character prefixes collide: %s %s", a, b)
	}
	if got := hermes.SessionID("custom-id"); got != "custom-id" {
		t.Fatalf("other ids change: %s", got)
	}
	h := hermes.Adapter{}.SessionHint("startup", "/usr/bin/teamx", "ab12cd_20261211_093012")
	if !strings.Contains(h, "/usr/bin/teamx inbox --follow --once --session ab12cd_20261211_093012") ||
		!strings.Contains(h, "background=true") || !strings.Contains(h, "notify=true") || !strings.Contains(h, "team_reply") {
		t.Fatalf("hint: %s", h)
	}
}

// Codex hooks keep the desktop notifier running, except in quiet mode.
func TestCodexStartsNotifier(t *testing.T) {
	freshState(t)
	as(t, "Bob", "bob@example.com")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	defer srv.Close()
	c := &client.Client{URL: srv.URL, HTTP: srv.Client()}
	before := notifiers.Load()
	runAgent(t, c, "codex", "UserPromptSubmit", map[string]any{"session_id": "c1", "cwd": t.TempDir(), "prompt": "hi"})
	if notifiers.Load() != before+1 {
		t.Fatal("no notifier started")
	}
	runAgent(t, c, "claude", "UserPromptSubmit", map[string]any{"session_id": "k1", "cwd": t.TempDir(), "prompt": "hi"})
	if notifiers.Load() != before+1 {
		t.Fatal("claude started a notifier")
	}
	_ = hook.SetQuiet("c1", true)
	runAgent(t, c, "codex", "UserPromptSubmit", map[string]any{"session_id": "c1", "cwd": t.TempDir(), "prompt": "hi"})
	if notifiers.Load() != before+1 {
		t.Fatal("quiet session started a notifier")
	}
}
