package claude

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/enyonee/teamx/internal/adapter"
)

// Inspect implements adapter.Adapter: hooks in the user settings and the project's
// settings.local.json, the MCP server in ~/.claude.json (top level or per project) or .mcp.json.
func (a Adapter) Inspect(projectDir string) adapter.Installation {
	in := adapter.Installation{Home: claudeDir(), Hooks: map[string][]string{}, EditEvent: "PostToolUse", PreEditEvent: "PreToolUse"}
	for _, p := range []string{filepath.Join(in.Home, "settings.json"), filepath.Join(projectDir, ".claude", "settings.local.json")} {
		if adapter.ReadJSONHooks(p, a.Name(), in.Hooks) {
			in.Files = append(in.Files, p)
		}
	}
	for _, p := range []string{claudeJSON(), filepath.Join(projectDir, ".mcp.json")} {
		if hasMCP(p) {
			in.MCP = p
			break
		}
	}
	// project-level wiring needs no user directory: Claude Code always counts as used
	in.Used = true
	return in
}

func hasMCP(p string) bool {
	b, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	var doc struct {
		Servers  map[string]json.RawMessage `json:"mcpServers"`
		Projects map[string]struct {
			Servers map[string]json.RawMessage `json:"mcpServers"`
		} `json:"projects"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return false
	}
	if _, ok := doc.Servers[mcpName]; ok {
		return true
	}
	// a user-level ~/.claude.json also keeps per-project servers
	for _, pr := range doc.Projects {
		if _, ok := pr.Servers[mcpName]; ok {
			return true
		}
	}
	return false
}
