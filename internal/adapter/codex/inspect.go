package codex

import (
	"os"
	"path/filepath"

	"github.com/enyonee/teamx/internal/adapter"
)

// Inspect implements adapter.Adapter: hooks in $CODEX_HOME/hooks.json, the MCP server in
// $CODEX_HOME/config.toml (the codex adapter has no project scope).
func (a Adapter) Inspect(string) adapter.Installation {
	home := codexHome()
	in := adapter.Installation{Home: home, Used: adapter.DirExists(home), Hooks: map[string][]string{},
		EditEvent: "PostToolUse", PreEditEvent: "PreToolUse"}
	if p := filepath.Join(home, "hooks.json"); adapter.ReadJSONHooks(p, a.Name(), in.Hooks) {
		in.Files = append(in.Files, p)
	}
	p := filepath.Join(home, "config.toml")
	if b, err := os.ReadFile(p); err == nil {
		if _, ok := mcpEntry(string(b), mcpName); ok {
			in.MCP = p
		}
	}
	// all of its wiring is user-level
	in.UserWired = len(in.Hooks) > 0 || in.MCP != ""
	return in
}
