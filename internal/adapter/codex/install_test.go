package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/enyonee/teamx/internal/adapter"
)

// Vectors computed independently (Python: json.dumps(sort_keys=True, separators=(",", ":"),
// ensure_ascii=False) + sha256) from Codex's normalized hook identity.
func TestTrustHash(t *testing.T) {
	cases := []struct {
		event, matcher string
		handler        map[string]any
		want           string
	}{
		{"PreToolUse", "Bash", map[string]any{"type": "command", "command": `rtk hook <x> & "q" é`},
			"sha256:0c066388f781cae59409332e33a394e645eade0dd1c732800943ebc484022403"},
		{"SessionEnd", "", map[string]any{"type": "command", "command": "/usr/bin/teamx hook --agent codex SessionEnd", "timeout": 2},
			"sha256:90c4af26d44009bc88f4d0454eb548e48836a5dd8118501e84405443b6278520"},
		// Stop takes no matcher: Codex leaves it out of the identity
		{"Stop", "ignored", map[string]any{"type": "command", "command": "s", "timeout": json.Number("10"), "statusMessage": "m"},
			"sha256:f575bc2def6cb2f7796a259dbe96bc813a2ab9917a073fa121bf60fcbded606b"},
	}
	for _, c := range cases {
		if got := TrustHash(c.event, c.matcher, c.handler); got != c.want {
			t.Fatalf("%s: %s, want %s", c.event, got, c.want)
		}
	}
	// SessionEnd timeouts are clamped to 1..3 s, as Codex normalises them before hashing
	a := TrustHash("SessionEnd", "", map[string]any{"command": "c", "timeout": 30})
	b := TrustHash("SessionEnd", "", map[string]any{"command": "c", "timeout": 3})
	if a != b {
		t.Fatal("SessionEnd timeout not clamped")
	}
}

const foreignHooks = `{
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "rtk hook codex"}]},
      {"matcher": "mcp__plane__workitem", "hooks": [{"type": "command", "command": "guard", "timeout": 5}]}
    ],
    "SessionStart": [
      {"matcher": "startup", "hooks": [{"type": "command", "command": "other-start"}]}
    ]
  }
}
`

const foreignConfig = `# my settings
model = "gpt-5"

[mcp_servers.plane]
command = "npx"
args = ["plane-mcp"]
env = { PLANE_API_KEY = "secret-value" }

[hooks.state."HOOKS:pre_tool_use:0:0"]
trusted_hash = "sha256:aaa"
`

func setup(t *testing.T) (home, hooksPath, configPath string) {
	t.Helper()
	t.Setenv("CODEX_HOME", t.TempDir())
	home = codexHome() // canonical, as Codex builds its trust keys from it
	hooksPath, configPath = filepath.Join(home, "hooks.json"), filepath.Join(home, "config.toml")
	if err := os.WriteFile(hooksPath, []byte(foreignHooks), 0o644); err != nil {
		t.Fatal(err)
	}
	key := tomlKey(hooksPath) // the path inside a TOML basic string (Windows backslashes escaped)
	cfg := strings.ReplaceAll(foreignConfig, "HOOKS", key[1:len(key)-1])
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return
}

type hooksFile struct {
	Hooks map[string][]struct {
		Matcher string           `json:"matcher"`
		Hooks   []map[string]any `json:"hooks"`
	} `json:"hooks"`
}

func readHooks(t *testing.T, p string) hooksFile {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var h hooksFile
	if err := json.Unmarshal(b, &h); err != nil {
		t.Fatal(err)
	}
	return h
}

type configDoc struct {
	Model      string                    `toml:"model"`
	MCPServers map[string]map[string]any `toml:"mcp_servers"`
	Hooks      struct {
		State map[string]struct {
			TrustedHash string `toml:"trusted_hash"`
		} `toml:"state"`
	} `toml:"hooks"`
}

func readConfig(t *testing.T, p string) (configDoc, string) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var c configDoc
	if _, err := toml.Decode(string(b), &c); err != nil {
		t.Fatalf("config.toml is not valid TOML: %v\n%s", err, b)
	}
	return c, string(b)
}

func TestInstallUninstall(t *testing.T) {
	home, hooksPath, configPath := setup(t)
	bin := absBin("/opt/teamx/bin/teamx")
	o := adapter.InstallOptions{Binary: bin}
	a := Adapter{}
	if _, err := a.Install(adapter.InstallOptions{Binary: bin, Scope: "project"}); err == nil {
		t.Fatal("project scope accepted")
	}
	if _, err := a.Install(adapter.InstallOptions{Binary: "teamx"}); err == nil {
		t.Fatal("relative binary accepted")
	}
	if _, err := a.Install(o); err != nil {
		t.Fatal(err)
	}
	h := readHooks(t, hooksPath)
	// the foreign PreToolUse groups stay as they were, ours (the warning before an edit) follows them
	if pre := h.Hooks["PreToolUse"]; len(pre) != 3 || pre[1].Hooks[0]["command"] != "guard" ||
		pre[2].Matcher != "apply_patch" || pre[2].Hooks[0]["command"] != hookCommand(bin, "PreToolUse") {
		t.Fatalf("PreToolUse: %+v", h.Hooks["PreToolUse"])
	}
	ss := h.Hooks["SessionStart"]
	if len(ss) != 2 || ss[0].Hooks[0]["command"] != "other-start" || ss[1].Hooks[0]["command"] != hookCommand(bin, "SessionStart") {
		t.Fatalf("SessionStart: %+v", ss)
	}
	c, text := readConfig(t, configPath)
	if c.Model != "gpt-5" || c.MCPServers["plane"]["command"] != "npx" || !strings.Contains(text, "# my settings") {
		t.Fatalf("foreign config lost:\n%s", text)
	}
	if c.MCPServers["team"]["command"] != bin {
		t.Fatalf("mcp: %+v", c.MCPServers["team"])
	}
	if c.Hooks.State[hooksPath+":pre_tool_use:0:0"].TrustedHash != "sha256:aaa" {
		t.Fatal("foreign trust entry lost")
	}
	// every teamx handler is trusted under its own index with the hash of its content
	for _, ev := range events {
		groups := h.Hooks[ev]
		gi := len(groups) - 1
		key := stateKey(hooksPath, ev, gi, 0)
		want := TrustHash(ev, matchers[ev], groups[gi].Hooks[0])
		if got := c.Hooks.State[key].TrustedHash; got != want {
			t.Fatalf("%s: trust %q, want %q", key, got, want)
		}
	}
	if pt := h.Hooks["PostToolUse"]; len(pt) != 1 || pt[0].Matcher != "apply_patch" {
		t.Fatalf("PostToolUse: %+v", pt)
	}
	if h.Hooks["SessionEnd"][0].Hooks[0]["timeout"].(float64) != 2 {
		t.Fatal("SessionEnd timeout")
	}

	// idempotent: a second install changes nothing
	hooksBefore, _ := os.ReadFile(hooksPath)
	_, cfgBefore := readConfig(t, configPath)
	if ch, err := a.Install(o); err != nil || strings.Contains(strings.Join(ch, "\n"), "updated") {
		t.Fatalf("reinstall: %v %v", ch, err)
	}
	hooksAfter, _ := os.ReadFile(hooksPath)
	_, cfgAfter := readConfig(t, configPath)
	if string(hooksBefore) != string(hooksAfter) || cfgBefore != cfgAfter {
		t.Fatal("reinstall changed files")
	}

	// the block is gone (hand-edited) and the user approved our SessionStart hook in /hooks:
	// Codex wrote its own state entry outside the block
	approved := "\n[hooks.state." + tomlKey(stateKey(hooksPath, "SessionStart", 1, 0)) + "]\ntrusted_hash = \"sha256:old\"\nenabled = true\n"
	outside, err := removeBlock(configPath, cfgAfter)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(outside+approved), 0o600); err != nil {
		t.Fatal(err)
	}
	// ...and another tool appended a SessionStart group after ours
	hf := readHooksRaw(t, hooksPath)
	hs := hf["hooks"].(map[string]any)
	hs["SessionStart"] = append(hs["SessionStart"].([]any), map[string]any{"hooks": []any{
		map[string]any{"type": "command", "command": "late-tool"}}})
	writeJSON(t, hooksPath, hf)

	if _, err := a.Install(o); err != nil {
		t.Fatalf("install over a Codex-written trust entry: %v", err)
	}
	c, text = readConfig(t, configPath) // a duplicate table would not parse
	h = readHooks(t, hooksPath)
	ss = h.Hooks["SessionStart"]
	if len(ss) != 4 || len(ss[1].Hooks) != 0 || ss[2].Hooks[0]["command"] != "late-tool" {
		t.Fatalf("SessionStart after reinstall: %+v", ss)
	}
	if _, ok := c.Hooks.State[stateKey(hooksPath, "SessionStart", 1, 0)]; ok {
		t.Fatal("stale trust entry of the old position kept")
	}
	if c.Hooks.State[stateKey(hooksPath, "SessionStart", 3, 0)].TrustedHash == "" {
		t.Fatal("new position not trusted")
	}

	// uninstall: foreign groups keep their indexes, everything of ours is gone
	if _, err := a.Uninstall(o); err != nil {
		t.Fatal(err)
	}
	h = readHooks(t, hooksPath)
	ss = h.Hooks["SessionStart"]
	if len(ss) != 3 || ss[0].Hooks[0]["command"] != "other-start" || len(ss[1].Hooks) != 0 || ss[2].Hooks[0]["command"] != "late-tool" {
		t.Fatalf("SessionStart after uninstall: %+v", ss)
	}
	for _, ev := range []string{"UserPromptSubmit", "Stop", "SubagentStop", "SessionEnd"} {
		if _, ok := h.Hooks[ev]; ok {
			t.Fatalf("%s left behind", ev)
		}
	}
	c, text = readConfig(t, configPath)
	if strings.Contains(text, "teamx") || c.MCPServers["team"] != nil || len(c.Hooks.State) != 1 {
		t.Fatalf("leftovers:\n%s", text)
	}
	if !strings.Contains(text, "# my settings") || c.MCPServers["plane"] == nil {
		t.Fatalf("foreign config lost:\n%s", text)
	}
	if ch, err := a.Uninstall(o); err != nil || len(ch) != 0 {
		t.Fatalf("second uninstall: %v %v", ch, err)
	}
	_ = home
}

func TestInstallFreshAndConflicts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	a := Adapter{}
	o := adapter.InstallOptions{Binary: absBin("/b/teamx")}
	if ch, err := a.Install(adapter.InstallOptions{Binary: absBin("/b/teamx"), DryRun: true}); err != nil || len(ch) != 2 {
		t.Fatalf("dry run: %v %v", ch, err)
	}
	if _, err := os.Stat(filepath.Join(home, "hooks.json")); !os.IsNotExist(err) {
		t.Fatal("dry run wrote files")
	}
	if _, err := a.Install(o); err != nil {
		t.Fatal(err)
	}
	c, _ := readConfig(t, filepath.Join(home, "config.toml"))
	if len(c.Hooks.State) != len(events) {
		t.Fatalf("state: %+v", c.Hooks.State)
	}
	if _, err := a.Uninstall(o); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	if strings.TrimSpace(string(b)) != "" {
		t.Fatalf("config left: %q", b)
	}

	// an unrelated server named "team" is not overwritten; a broken config is not touched
	cfg := filepath.Join(home, "config.toml")
	_ = os.WriteFile(cfg, []byte("[mcp_servers.team]\ncommand = \"other\"\n"), 0o600)
	if _, err := a.Install(o); err == nil || !strings.Contains(err.Error(), "unrelated") {
		t.Fatalf("conflict: %v", err)
	}
	_ = os.WriteFile(cfg, []byte("this is = = not toml"), 0o600)
	if _, err := a.Install(o); err == nil {
		t.Fatal("broken config accepted")
	}
}

func readHooksRaw(t *testing.T, p string) map[string]any {
	t.Helper()
	b, _ := os.ReadFile(p)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func writeJSON(t *testing.T, p string, v any) {
	t.Helper()
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A config linked from a dotfiles repository stays a link through install and uninstall.
func TestInstallKeepsSymlinkedConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	real := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(real, []byte(foreignConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "config.toml")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("cannot create a symbolic link here (Windows needs developer mode or admin): %v", err)
	}
	o := adapter.InstallOptions{Binary: absBin("/b/teamx")}
	for i, step := range []func(adapter.InstallOptions) ([]string, error){Adapter{}.Install, Adapter{}.Uninstall} {
		if _, err := step(o); err != nil {
			t.Fatal(err)
		}
		if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("step %d replaced the link with a regular file", i)
		}
		b, _ := os.ReadFile(real)
		if has := strings.Contains(string(b), "teamx"); has != (i == 0) {
			t.Fatalf("step %d: real file has teamx=%v:\n%s", i, has, b)
		}
	}
}

// A block whose end marker was deleted by hand: uninstall (and install) refuse instead of
// cutting the rest of config.toml, and change nothing.
func TestBrokenBlockRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	o := adapter.InstallOptions{Binary: absBin("/b/teamx")}
	if _, err := (Adapter{}).Install(o); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, "config.toml")
	b, _ := os.ReadFile(cfg)
	broken := strings.Replace(string(b), blockEnd, "", 1) + "\n[mcp_servers.after]\ncommand = \"keep-me\"\n"
	if err := os.WriteFile(cfg, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	hooks, _ := os.ReadFile(filepath.Join(home, "hooks.json"))
	for name, step := range map[string]func(adapter.InstallOptions) ([]string, error){
		"uninstall": Adapter{}.Uninstall, "install": Adapter{}.Install} {
		if _, err := step(o); err == nil || !strings.Contains(err.Error(), "end marker") {
			t.Errorf("%s: %v", name, err)
		}
		after, _ := os.ReadFile(cfg)
		h, _ := os.ReadFile(filepath.Join(home, "hooks.json"))
		if string(after) != broken || string(h) != string(hooks) {
			t.Fatalf("%s changed files:\n%s", name, after)
		}
	}
}

// absBin makes a Unix-style test path absolute on Windows too (C:\opt\teamx).
func absBin(p string) string {
	if runtime.GOOS == "windows" {
		return "C:" + filepath.FromSlash(p)
	}
	return p
}
