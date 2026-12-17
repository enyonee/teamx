package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/ident"
	"github.com/enyonee/teamx/internal/privacy"
)

// whoami writes the identity into the config; the environment still wins, git comes last.
func TestWhoamiConfigIdentity(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("TEAMX_CONFIG", cfg)
	t.Setenv("TEAMX_USER_NAME", "")
	t.Setenv("TEAMX_USER_EMAIL", "")
	_ = os.WriteFile(cfg, []byte(`{"url":"http://x:1","quiet":true}`), 0o600)
	var out, errw bytes.Buffer
	cwd := t.TempDir()
	if err := whoamiCmd([]string{"--set-name", "Ruslan S", "--set-email", "Ruslan@Example.com"}, &out, &errw, cwd); err != nil {
		t.Fatal(err)
	}
	a, nameFrom, emailFrom := ident.ActorSources(cwd, "")
	if a.Name != "Ruslan S" || a.Email != "ruslan@example.com" || !strings.HasPrefix(nameFrom, "user_name in") || !strings.HasPrefix(emailFrom, "user_email in") {
		t.Fatalf("config identity: %+v %q %q", a, nameFrom, emailFrom)
	}
	if c := client.LoadConfig(); c.URL != "http://x:1" || !c.Quiet {
		t.Fatalf("other keys lost: %+v", c)
	}
	t.Setenv("TEAMX_USER_EMAIL", "env@example.com")
	if a, _, from := ident.ActorSources(cwd, ""); a.Email != "env@example.com" || from != "TEAMX_USER_EMAIL" {
		t.Fatalf("env first: %+v %q", a, from)
	}
	if err := whoamiCmd([]string{"--set-email", "not-an-email"}, &out, &errw, cwd); err == nil {
		t.Fatal("a bad e-mail was stored")
	}
	if err := whoamiCmd([]string{"--set-name", ""}, &out, &errw, cwd); err != nil || client.LoadConfig().UserName != "" {
		t.Fatalf("remove: %v", err)
	}
	if !strings.Contains(out.String(), "key:") {
		t.Fatalf("output: %s", out.String())
	}
}

// teamx private on|off|status for one session and for all.
func TestPrivateCmd(t *testing.T) {
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_PRIVATE", "")
	t.Setenv("TEAMX_URL", "http://127.0.0.1:1") // no server: the mark is local
	var out, errw bytes.Buffer
	cwd := t.TempDir()
	if err := privateCmd([]string{"on", "--session", "s1"}, &out, &errw, cwd); err != nil || !privacy.SessionOn("s1") {
		t.Fatalf("on: %v", err)
	}
	if privacy.WhySession(cwd, "r", "s1") == "" || privacy.WhySession(cwd, "r", "s2") != "" {
		t.Fatal("WhySession")
	}
	out.Reset()
	if err := privateCmd([]string{"status", "--session", "s1"}, &out, &errw, cwd); err != nil || !strings.Contains(out.String(), "private mode on") {
		t.Fatalf("status: %v %q", err, out.String())
	}
	if err := privateCmd([]string{"off", "--session", "s1"}, &out, &errw, cwd); err != nil || privacy.SessionOn("s1") {
		t.Fatalf("off: %v", err)
	}
	if err := privateCmd([]string{"on", "--global"}, &out, &errw, cwd); err != nil || privacy.Why(cwd, "r") == "" {
		t.Fatalf("global on: %v", err)
	}
	if err := privateCmd([]string{"off", "--global"}, &out, &errw, cwd); err != nil || privacy.Why(cwd, "r") != "" {
		t.Fatalf("global off: %v", err)
	}
	if err := privateCmd([]string{"maybe"}, &out, &errw, cwd); err == nil {
		t.Fatal("bad verb accepted")
	}
}

// The person's notifier (no session of its own) shows no notification for a question
// addressed to a session in quiet mode; the line still comes.
func TestNotifierHonoursSessionQuiet(t *testing.T) {
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("TEAMX_NOTIFY", "")
	t.Setenv("TEAMX_QUIET", "")
	f := &fakeInbox{users: map[string]bool{}, state: map[string][]core.InboxItem{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	if err := hook.SetQuiet("quiet-s", true); err != nil {
		t.Fatal(err)
	}
	follow := func(d time.Duration) string {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		var out, errw syncBuf
		x := &cli{c: &client.Client{URL: srv.URL, HTTP: srv.Client()}, cwd: t.TempDir(), out: &out, errw: &errw, now: time.Now}
		_ = x.inboxCtx(ctx, []string{"--follow", "--once", "--session", "notifier-test", "--interval", "1s"})
		return out.String()
	}
	follow(300 * time.Millisecond) // baseline
	shown := len(fakeDesktop.list())
	quietQ := q(21, "bob@example.com", "alice@example.com", "to the quiet session", "pending", nil)
	quietQ.TargetSession = "quiet-s"
	loudQ := q(22, "bob@example.com", "alice@example.com", "to a live session", "pending", nil)
	loudQ.TargetSession = "loud-s"
	f.set(func(st map[string][]core.InboxItem) { st["to_me"] = []core.InboxItem{quietQ, loudQ} })
	if got := follow(1500 * time.Millisecond); !strings.Contains(got, "#21") || !strings.Contains(got, "#22") {
		t.Fatalf("lines: %q", got)
	}
	got := fakeDesktop.list()[shown:]
	b, _ := json.Marshal(got)
	if len(got) != 1 || !strings.Contains(got[0], "to a live session") {
		t.Fatalf("notifications: %s", b)
	}
}
