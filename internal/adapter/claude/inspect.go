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
	if p := filepath.Join(in.Home, "settings.json"); adapter.ReadJSONHooks(p, a.Name(), in.Hooks) {
		in.Files = append(in.Files, p)
		in.UserWired = len(in.Hooks) > 0
	}
	if p := filepath.Join(projectDir, ".claude", "settings.local.json"); adapter.ReadJSONHooks(p, a.Name(), in.Hooks) {
		in.Files = append(in.Files, p)
	}
	if top, project := hasMCP(claudeJSON()); top || project {
		in.MCP = claudeJSON()
		in.UserWired = in.UserWired || top
	} else if top, _ := hasMCP(filepath.Join(projectDir, ".mcp.json")); top {
		in.MCP = filepath.Join(projectDir, ".mcp.json")
	}
	// project-level wiring needs no user directory: Claude Code always counts as used
	in.Used = true
	return in
}

// hasMCP reports whether p configures the teamx MCP server at its top level and whether it
// does under one of its per-project entries.
func hasMCP(p string) (top, project bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return false, false
	}
	var doc struct {
		Servers  map[string]json.RawMessage `json:"mcpServers"`
		Projects map[string]struct {
			Servers map[string]json.RawMessage `json:"mcpServers"`
		} `json:"projects"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return false, false
	}
	_, top = doc.Servers[mcpName]
	// a user-level ~/.claude.json also keeps per-project servers
	for _, pr := range doc.Projects {
		if _, ok := pr.Servers[mcpName]; ok {
			project = true
		}
	}
	return top, project
}
