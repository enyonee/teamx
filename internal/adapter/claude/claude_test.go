package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/adapter"
	"github.com/enyonee/teamx/internal/api"
)

func TestParse(t *testing.T) {
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	a := Adapter{}
	cases := []struct {
		native, input string
		check         func(*api.Event) bool
	}{
		{"SessionStart", `{"session_id":"s1","cwd":"/w","source":"resume","hook_event_name":"SessionStart"}`,
			func(e *api.Event) bool { return e.Type == api.SessionStart && e.Source == "resume" && e.Cwd == "/w" }},
		{"UserPromptSubmit", `{"session_id":"s1","prompt":"do it"}`,
			func(e *api.Event) bool { return e.Type == api.Prompt && e.Text == "do it" }},
		{"SubagentStop", `{"session_id":"s1","agent_type":"Explore","agent_id":"x","last_assistant_message":"found"}`,
			func(e *api.Event) bool {
				return e.Type == api.SubagentDone && e.AgentType == "Explore" && e.Text == "found"
			}},
		{"Stop", `{"session_id":"s1","last_assistant_message":"done"}`,
			func(e *api.Event) bool { return e.Type == api.TurnEnd && e.Text == "done" }},
		{"SessionEnd", `{"session_id":"s1","reason":"exit"}`,
			func(e *api.Event) bool { return e.Type == api.SessionEnd && e.Reason == "exit" }},
	}
	for _, c := range cases {
		e, err := a.Parse(c.native, []byte(c.input))
		if err != nil || e == nil || e.SessionID != "s1" || !c.check(e) {
			t.Fatalf("%s: %+v %v", c.native, e, err)
		}
	}
	// prompt-suggestion helper: SubagentStop without agent_type is dropped
	if e, err := a.Parse("SubagentStop", []byte(`{"session_id":"s1","last_assistant_message":"suggestion"}`)); e != nil || err != nil {
		t.Fatalf("helper not dropped: %+v %v", e, err)
	}
	if _, err := a.Parse("Bogus", []byte(`{}`)); err == nil {
		t.Fatal("unknown event accepted")
	}
	if _, err := a.Parse("Stop", []byte(`not json`)); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestRender(t *testing.T) {
	a := Adapter{}
	out := a.Render("UserPromptSubmit", api.EventResponse{Context: "ctx <b>"})
	var v struct {
		H struct {
			Name string `json:"hookEventName"`
			Ctx  string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.H.Name != "UserPromptSubmit" || v.H.Ctx != "ctx <b>" {
		t.Fatalf("%s %v", out, err)
	}
	if a.Render("Stop", api.EventResponse{Context: "x"}) != nil || a.Render("SessionStart", api.EventResponse{}) != nil {
		t.Fatal("unexpected output")
	}
}

func TestTranscriptExcerpt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"fix the bug, key sk-` + `ant-abcdefghijklmnopqrstuv"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Looking."},{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"secret output"}]}}`,
		`{"type":"user","message":{"role":"user","content":"<task-notification>done</task-notification>"}}`,
		`garbage`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Fixed."}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := TranscriptExcerpt(p)
	want := "USER: fix the bug, key [REDACTED:api-key]\nASSISTANT: Looking.\nASSISTANT: Fixed."
	if got != want {
		t.Fatalf("got %q", got)
	}
	if TranscriptExcerpt(filepath.Join(t.TempDir(), "missing")) != "" || TranscriptExcerpt("") != "" {
		t.Fatal("missing file")
	}
}

func readJSON(t *testing.T, p string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func countOurHooks(settings map[string]any) int {
	n := 0
	hooks, _ := settings["hooks"].(map[string]any)
	for _, groups := range hooks {
		for _, g := range groups.([]any) {
			for _, h := range g.(map[string]any)["hooks"].([]any) {
				if isOurHook(h) {
					n++
				}
			}
		}
	}
	return n
}

func TestInstallUserScope(t *testing.T) {
	noClaudeCLI(t)
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	settings := filepath.Join(dir, "settings.json")
	claudeJSON := filepath.Join(dir, ".claude.json")
	foreign := `{"model":"opus","hooks":{"Stop":[{"hooks":[{"type":"command","command":"notify-send done"}]}]}}`
	if err := os.WriteFile(settings, []byte(foreign), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeJSON, []byte(`{"numStartups": 12345678901234567, "mcpServers":{"other":{"command":"x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := Adapter{}
	bin := "/opt/team x/teamx"
	if runtime.GOOS == "windows" {
		bin = `C:\opt\team_x\teamx.exe` // a space needs an 8.3 name there; covered in package cmdline
	}
	opts := adapter.InstallOptions{Scope: "user", Binary: bin}
	for range 2 {
		if _, err := a.Install(opts); err != nil {
			t.Fatal(err)
		}
	}
	s := readJSON(t, settings)
	if countOurHooks(s) != len(events) || s["model"] != "opus" {
		t.Fatalf("settings: %v", s)
	}
	stop := s["hooks"].(map[string]any)["Stop"].([]any)
	if len(stop) != 2 || !strings.Contains(stop[1].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"].(string),
		hookCommand(bin, "Stop")) {
		t.Fatalf("stop hooks: %v", stop)
	}
	cj, _ := os.ReadFile(claudeJSON)
	if !strings.Contains(string(cj), "12345678901234567") {
		t.Fatalf("large number not preserved: %s", cj)
	}
	m := readJSON(t, claudeJSON)["mcpServers"].(map[string]any)
	if m["other"] == nil || !isOurMCP(m["team"]) {
		t.Fatalf("mcp: %v", m)
	}
	if st, _ := os.Stat(settings); runtime.GOOS != "windows" && st.Mode().Perm() != 0o644 { // Windows keeps no Unix modes
		t.Fatalf("mode changed: %v", st.Mode())
	}

	if _, err := a.Uninstall(opts); err != nil {
		t.Fatal(err)
	}
	s = readJSON(t, settings)
	if countOurHooks(s) != 0 || len(s["hooks"].(map[string]any)["Stop"].([]any)) != 1 {
		t.Fatalf("after uninstall: %v", s)
	}
	m = readJSON(t, claudeJSON)["mcpServers"].(map[string]any)
	if _, ok := m["team"]; ok || m["other"] == nil {
		t.Fatalf("mcp after uninstall: %v", m)
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "*.teamx-backup-*"))
	if len(backups) == 0 {
		t.Fatal("no backups written")
	}
}

func TestInstallProjectScopeAndConflict(t *testing.T) {
	dir := t.TempDir()
	a := Adapter{}
	opts := adapter.InstallOptions{Scope: "project", ProjectDir: dir, Binary: absBin("/usr/local/bin/teamx")}
	if _, err := a.Install(opts); err != nil {
		t.Fatal(err)
	}
	s := readJSON(t, filepath.Join(dir, ".claude", "settings.local.json"))
	if countOurHooks(s) != len(events) || len(s["enabledMcpjsonServers"].([]any)) != 1 {
		t.Fatalf("%v", s)
	}
	if !isOurMCP(readJSON(t, filepath.Join(dir, ".mcp.json"))["mcpServers"].(map[string]any)["team"]) {
		t.Fatal("mcp not installed")
	}
	ch, err := a.Install(opts)
	if err != nil || len(ch) != 0 {
		t.Fatalf("second install changed files: %v %v", ch, err)
	}
	if _, err := a.Uninstall(opts); err != nil {
		t.Fatal(err)
	}
	s = readJSON(t, filepath.Join(dir, ".claude", "settings.local.json"))
	if len(s) != 0 {
		t.Fatalf("leftovers: %v", s)
	}

	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, ".mcp.json"), []byte(`{"mcpServers":{"team":{"command":"someone-else"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(adapter.InstallOptions{Scope: "project", ProjectDir: other, Binary: absBin("/usr/local/bin/teamx")}); err == nil {
		t.Fatal("overwrote an unrelated MCP server")
	}
	if _, err := os.Stat(filepath.Join(other, ".claude", "settings.local.json")); !os.IsNotExist(err) {
		t.Fatal("settings written despite the conflict")
	}
}

// noClaudeCLI makes the installer write ~/.claude.json itself, as without a claude binary.
func noClaudeCLI(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

// The notice goes to the person as systemMessage, with or without context, only on the events
// that show it; no notice, no systemMessage.
func TestRenderNotice(t *testing.T) {
	a := Adapter{}
	for _, ev := range []string{"SessionStart", "UserPromptSubmit"} {
		var v map[string]any
		if err := json.Unmarshal(a.Render(ev, api.EventResponse{Context: "c", Notice: "teamx: question #1"}), &v); err != nil {
			t.Fatal(err)
		}
		if v["systemMessage"] != "teamx: question #1" || v["hookSpecificOutput"] == nil {
			t.Fatalf("%s: %v", ev, v)
		}
		v = nil
		_ = json.Unmarshal(a.Render(ev, api.EventResponse{Notice: "n"}), &v)
		if v["systemMessage"] != "n" || v["hookSpecificOutput"] != nil {
			t.Fatalf("%s notice only: %v", ev, v)
		}
		if out := a.Render(ev, api.EventResponse{Context: "c"}); strings.Contains(string(out), "systemMessage") {
			t.Fatalf("%s: systemMessage without a notice: %s", ev, out)
		}
	}
	if a.Render("Stop", api.EventResponse{Notice: "n"}) != nil {
		t.Fatal("Stop must print nothing")
	}
}

// absBin makes a Unix-style test path absolute on Windows too (C:\usr\local\bin\teamx).
func absBin(p string) string {
	if runtime.GOOS == "windows" {
		return "C:" + filepath.FromSlash(p)
	}
	return p
}

// The session's directory is Claude Code's project directory, not the shell's current one
// (production: a session started in the home directory that looked into a worktree was
// recorded with that worktree's repository and branch).
func TestParseProjectDir(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	in := []byte(`{"session_id":"s1","cwd":"/elsewhere/worktree","prompt":"x"}`)
	for _, native := range []string{"SessionStart", "UserPromptSubmit", "Stop"} {
		if e, err := (Adapter{}).Parse(native, in); err != nil || e.Cwd != root {
			t.Fatalf("%s: %+v %v", native, e, err)
		}
	}
	// the edit check resolves the tool's paths against the shell's directory
	if _, cwd, _, _ := (Adapter{}).PreEdit("PreToolUse", []byte(`{"session_id":"s1","cwd":"/elsewhere/worktree","tool_input":{"file_path":"a.go"}}`)); cwd != "/elsewhere/worktree" {
		t.Fatalf("pre-edit cwd %q", cwd)
	}
	for _, bad := range []string{"relative/dir", root + "/missing"} {
		t.Setenv("CLAUDE_PROJECT_DIR", bad)
		if e, _ := (Adapter{}).Parse("UserPromptSubmit", in); e.Cwd != "/elsewhere/worktree" {
			t.Fatalf("%q: cwd %q", bad, e.Cwd)
		}
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", " cd74bc31 ")
	if got := (Adapter{}).EnvSession(); got != "cd74bc31" {
		t.Fatalf("env session %q", got)
	}
}
