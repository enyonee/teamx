package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/hook"
)

// A new question shows once on the desktop, however many follow commands of the person see
// it; TEAMX_NOTIFY=0, "notify": false and quiet mode turn the notification off, not the line.
func TestFollowDesktopNotificationOnce(t *testing.T) {
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_NOTIFY", "")
	t.Setenv("TEAMX_QUIET", "")
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	shown := len(fakeDesktop.list())
	follow := func(session string) string {
		var out, errw syncBuf
		x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
		err := x.inboxCtx(context.Background(), []string{"--follow", "--once", "--session", session, "--interval", "1s"})
		if err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	// a baseline per session first, then the question arrives for both
	for _, s := range []string{"s1", "s2"} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		var out, errw syncBuf
		x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
		_ = x.inboxCtx(ctx, []string{"--follow", "--once", "--session", s, "--interval", "1s"})
		cancel()
	}
	f.set(func(st map[string][]core.InboxItem) {
		st["to_me"] = []core.InboxItem{q(9, "Bob <bob@example.com>", "alice@example.com", "is the\nMR merged?", "pending", nil)}
	})
	if a, b := follow("s1"), follow("s2"); !strings.Contains(a, "question #9") || !strings.Contains(b, "question #9") {
		t.Fatalf("lines: %q %q", a, b)
	}
	got := fakeDesktop.list()[shown:]
	if len(got) != 1 || got[0] != "teamx: вопрос от Bob <bob@example.com> | #9 is the MR merged?" {
		t.Fatalf("notifications: %q", got)
	}

	// off switches: the line still comes, the notification does not
	for i, off := range []func(){
		func() { t.Setenv("TEAMX_NOTIFY", "0") },
		func() {
			t.Setenv("TEAMX_NOTIFY", "")
			_ = os.WriteFile(client.ConfigPath(), []byte(`{"url":"`+srv.URL+`","notify":false}`), 0o600)
		},
	} {
		off()
		n := len(fakeDesktop.list())
		id := int64(100 + i)
		f.set(func(st map[string][]core.InboxItem) {
			st["to_me"] = append(st["to_me"], q(id, "bob@example.com", "alice@example.com", "x", "pending", nil))
		})
		if !strings.Contains(follow("s1"), "question #") || len(fakeDesktop.list()) != n {
			t.Fatalf("notification despite the off switch: %q", fakeDesktop.list()[n:])
		}
	}
}

// Quiet mode stops an agent's follow command at once with a line saying why; a person's own
// --follow keeps running.
func TestFollowStopsInQuietMode(t *testing.T) {
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_QUIET", "")
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	if err := hook.SetQuiet("s1", true); err != nil {
		t.Fatal(err)
	}
	var out, errw syncBuf
	x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
	done := make(chan error, 1)
	go func() { done <- x.inboxCtx(context.Background(), []string{"--follow", "--once", "--session", "s1"}) }()
	select {
	case err := <-done:
		if err != nil || !strings.Contains(errw.String(), "quiet mode is on") || out.String() != "" {
			t.Fatalf("err %v, stderr %q, stdout %q", err, errw.String(), out.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("--once kept running in quiet mode")
	}
	// a running follower stops at its next poll once the session goes quiet
	go func() {
		done <- x.inboxCtx(context.Background(), []string{"--follow", "--once", "--session", "s2", "--interval", "1s"})
	}()
	time.Sleep(200 * time.Millisecond)
	_ = hook.SetQuiet("s2", true)
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("the follower did not notice quiet mode")
	}
	// a person's own follow is not an agent's: it runs
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	t.Setenv("TEAMX_QUIET", "1")
	var errw2 syncBuf
	x.errw = &errw2
	_ = x.inboxCtx(ctx, []string{"--follow", "--interval", "1s"})
	if strings.Contains(errw2.String(), "quiet mode") {
		t.Fatalf("a person's follow stopped: %s", errw2.String())
	}
}

// `teamx quiet` without --session takes the latest session seen in this directory and says
// which; --global writes the config and keeps its other keys.
func TestQuietCommand(t *testing.T) {
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	cfg := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("TEAMX_CONFIG", cfg)
	t.Setenv("TEAMX_QUIET", "")
	run := func(cwd string, args ...string) (string, error) {
		var out, errw bytes.Buffer
		err := quietCmd(args, &out, &errw, cwd)
		return out.String(), err
	}
	if _, err := run("/w", "on"); err == nil || !strings.Contains(err.Error(), "--session") {
		t.Fatalf("no session known: %v", err)
	}
	if _, err := run("/w", "loud"); err == nil {
		t.Fatal("bad verb accepted")
	}
	writeSessions(t, `[{"session":"old","agent":"claude","cwd":"/w","seen":"2026-12-10T10:00:00Z"},
		{"session":"new","agent":"codex","cwd":"/elsewhere","seen":"2026-12-11T10:00:00Z"}]`)
	out, err := run("/w/sub", "on")
	if err != nil || !strings.Contains(out, "session old") || !hook.QuietSession("old") || hook.QuietSession("new") {
		t.Fatalf("on: %q %v", out, err)
	}
	if out, _ := run("/w", "status"); !strings.Contains(out, "quiet mode on") || !strings.Contains(out, "Every session: quiet mode off") {
		t.Fatalf("status: %q", out)
	}
	if _, err := run("/x", "off", "--session", "old"); err != nil || hook.QuietSession("old") {
		t.Fatalf("off: %v", err)
	}
	_ = os.WriteFile(cfg, []byte(`{"url":"http://x","private_repos":["a/*"]}`), 0o600)
	if _, err := run("/x", "on", "--global"); err != nil || !hook.QuietGlobal() {
		t.Fatalf("global on: %v", err)
	}
	if c := client.LoadConfig(); c.URL != "http://x" || len(c.PrivateRepos) != 1 {
		t.Fatalf("config lost keys: %+v", c)
	}
	// install saves the URL and keeps quiet mode
	if _, err := client.SaveConfig(client.Config{URL: "http://y"}); err != nil || !client.LoadConfig().Quiet {
		t.Fatalf("install dropped quiet: %v", err)
	}
	if _, err := run("/x", "off", "--global"); err != nil || hook.QuietGlobal() {
		t.Fatalf("global off: %v", err)
	}
}

func writeSessions(t *testing.T, body string) {
	t.Helper()
	dir := os.Getenv("TEAMX_STATE_DIR")
	if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The notifier command passes the text as an argument, never through a shell.
func TestNotifyCommandArgs(t *testing.T) {
	cmd := notifyCommand(context.Background(), "linux", "teamx: вопрос от Bob", "$(rm -rf /) `x`")
	if cmd == nil {
		t.Skip("notify-send is not installed here")
	}
	if a := cmd.Args; a[len(a)-1] != "$(rm -rf /) `x`" || a[len(a)-2] != "teamx: вопрос от Bob" || a[len(a)-3] != "--" {
		t.Fatalf("args: %q", a)
	}
}
