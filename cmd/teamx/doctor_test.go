package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/adapter"
)

// doctorEnv isolates everything doctor reads: HOME, the agent homes, the spool, the config.
func doctorEnv(t *testing.T) (home, bin string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // the home directory on Windows
	for _, k := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "HERMES_HOME",
		"TEAMX_URL", "TEAMX_CONFIG", "TEAMX", "TEAMX_REPO", "TEAMX_TASK", "TEAMX_PRIVATE"} {
		t.Setenv(k, "")
	}
	t.Setenv("TEAMX_SPOOL", filepath.Join(home, "spool"))
	t.Setenv("TEAMX_USER_NAME", "Alice")
	t.Setenv("TEAMX_USER_EMAIL", "alice@example.com")
	t.Setenv("TEAMX_HOST", "laptop")
	t.Setenv("PATH", t.TempDir()) // no `claude` CLI: install edits the files directly
	bin = filepath.Join(home, "bin", "teamx")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return home, bin
}

func healthServer(t *testing.T, version string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"version":"` + version + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func doctor(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var out, errw bytes.Buffer
	code := doctorCmd(args, &out, &errw, t.TempDir())
	return out.String(), code
}

func line(t *testing.T, out, name string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && strings.HasPrefix(strings.TrimSpace(l), f[0]) && strings.Join(f[1:], " ") != "" &&
			(f[1] == name || strings.HasPrefix(strings.Join(f[1:], " "), name)) {
			return l
		}
	}
	t.Fatalf("no %q line in:\n%s", name, out)
	return ""
}

func TestDoctorNothingInstalled(t *testing.T) {
	doctorEnv(t)
	srv := healthServer(t, "v0.2.0")
	t.Setenv("TEAMX_URL", srv.URL)
	out, code := doctor(t)
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for _, want := range []string{"ok    server", "(URL from TEAMX_URL)", "server v0.2.0",
		"ok    identity", `"alice@example.com"`, "warn  repository", "ok    codex", "ok    hermes",
		"warn  claude hooks", "fix: teamx install --agent claude", "ok    spool", "ok    circuit breaker", "0 fail"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report lacks %q:\n%s", want, out)
		}
	}
}

func TestDoctorServerDownExitsNonZero(t *testing.T) {
	doctorEnv(t)
	t.Setenv("TEAMX_URL", "http://127.0.0.1:1")
	out, code := doctor(t, "--timeout", "1s")
	if code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, out)
	}
	mustHave(t, out, "fail  server", "connection refused", "fix: nothing listens there", "1 fail")
	jout, jcode := doctor(t, "--json", "--timeout", "1s")
	var rep struct {
		OK     bool    `json:"ok"`
		Checks []check `json:"checks"`
	}
	if jcode != 1 || json.Unmarshal([]byte(jout), &rep) != nil || rep.OK || rep.Checks[0].Name != "server" || rep.Checks[0].Status != "fail" {
		t.Fatalf("json report (exit %d): %s", jcode, jout)
	}
}

func TestDoctorInstalledAgents(t *testing.T) {
	home, bin := doctorEnv(t)
	srv := healthServer(t, "v0.2.0")
	t.Setenv("TEAMX_URL", srv.URL)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("HERMES_HOME", filepath.Join(home, "hermes"))
	for _, d := range []string{"claude", "codex", "hermes"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"claude", "codex", "hermes"} {
		a, err := adapter.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Install(adapter.InstallOptions{Scope: "user", Binary: bin}); err != nil {
			t.Fatalf("install %s: %v", name, err)
		}
	}
	out, code := doctor(t)
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for _, a := range []string{"claude", "codex", "hermes"} {
		mustHave(t, out, "ok    "+a+" hooks", "ok    "+a+" MCP")
	}
	if strings.Contains(out, "warn  claude") || strings.Contains(out, "warn  codex") || strings.Contains(out, "warn  hermes") {
		t.Fatalf("unexpected agent warning:\n%s", out)
	}
	mustHave(t, out, "ok    claude edit hook", "ok    codex edit hook", "ok    hermes edit hook", "ok    private mode", "off here",
		"ok    claude pre-edit hook", "ok    codex pre-edit hook", "ok    quiet mode")
	if strings.Contains(out, "hermes pre-edit hook") {
		t.Fatalf("hermes has no pre-edit hook:\n%s", out)
	}

	// hooks installed by teamx v0.1 have no edit hook: doctor asks for a reinstall
	codexHooks := filepath.Join(home, "codex", "hooks.json")
	b, err := os.ReadFile(codexHooks)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc["hooks"], "PostToolUse")
	delete(doc["hooks"], "PreToolUse")
	if b, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexHooks, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEAMX_PRIVATE", "1")
	out, _ = doctor(t)
	mustHave(t, out, "ok    codex hooks", "warn  codex edit hook", "PostToolUse is not wired", "warn  codex pre-edit hook",
		"fix: reinstall: teamx install --agent codex", "ok    private mode", "on here (TEAMX_PRIVATE is set)")
	t.Setenv("TEAMX_PRIVATE", "")

	// one agent loses its MCP entry, another its binary
	if err := os.WriteFile(filepath.Join(home, "codex", "config.toml"), []byte("model = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	out, code = doctor(t)
	mustHave(t, out, "warn  codex MCP", "fix: teamx install --agent codex", "fail  claude hooks", "no longer exists")
	if code != 1 {
		t.Fatalf("a missing binary must fail, exit %d:\n%s", code, out)
	}
}

func TestDoctorSpoolBreakerAndSwitch(t *testing.T) {
	home, _ := doctorEnv(t)
	srv := healthServer(t, "v0.2.0")
	t.Setenv("TEAMX_URL", srv.URL)
	t.Setenv("TEAMX", "off")
	sp := filepath.Join(home, "spool")
	if err := os.MkdirAll(sp, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"1-a.json", "2-b.json", ".3-c.json.tmp"} {
		if err := os.WriteFile(filepath.Join(sp, n), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sp, ".server-down"), []byte(srv.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := doctor(t)
	if code != 0 {
		t.Fatalf("warnings must not fail: exit %d\n%s", code, out)
	}
	mustHave(t, out, "warn  switch", "TEAMX=off", "warn  spool", "2 events waiting", "teamx spool flush",
		"warn  circuit breaker", "hooks skip "+srv.URL)
}

func TestDoctorServerVersionAndSlow(t *testing.T) {
	doctorEnv(t)
	old := version
	version = "v0.2.0"
	t.Cleanup(func() { version = old })
	srv := healthServer(t, "v0.1.1")
	t.Setenv("TEAMX_URL", srv.URL)
	out, _ := doctor(t)
	mustHave(t, out, "warn  server", "client and server versions differ")

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1600 * time.Millisecond)
		_, _ = w.Write([]byte(`{"ok":true,"version":"v0.2.0"}`))
	}))
	defer slow.Close()
	t.Setenv("TEAMX_URL", slow.URL)
	out, _ = doctor(t)
	mustHave(t, out, "warn  server", "slow answer")
}

func TestDoctorIdentity(t *testing.T) {
	doctorEnv(t)
	t.Setenv("TEAMX_USER_EMAIL", "")
	t.Setenv("TEAMX_URL", healthServer(t, "dev").URL)
	out, _ := doctor(t)
	mustHave(t, out, "warn  identity", "no e-mail")
	t.Setenv("TEAMX_USER_NAME", "")
	t.Setenv("USER", "")
	t.Setenv("USERNAME", "") // Windows
	out, code := doctor(t)
	if code != 1 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	mustHave(t, out, "fail  identity", "git config --global user.name")
}
