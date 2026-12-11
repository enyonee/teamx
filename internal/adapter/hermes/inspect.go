package hermes

import (
	"os"
	"path/filepath"

	"github.com/enyonee/teamx/internal/adapter"
	"gopkg.in/yaml.v3"
)

// Inspect implements adapter.Adapter: hooks and the MCP server in $HERMES_HOME/config.yaml
// (the hermes adapter has no project scope).
func (a Adapter) Inspect(string) adapter.Installation {
	home := hermesHome()
	in := adapter.Installation{Home: home, Used: adapter.DirExists(home), Hooks: map[string][]string{},
		EditEvent: "post_tool_call"}
	p := filepath.Join(home, "config.yaml")
	b, err := os.ReadFile(p)
	if err != nil {
		return in
	}
	var doc struct {
		Hooks map[string][]struct {
			Command string `yaml:"command"`
		} `yaml:"hooks"`
		Servers map[string]any `yaml:"mcp_servers"`
	}
	if yaml.Unmarshal(b, &doc) != nil {
		return in
	}
	in.Files = append(in.Files, p)
	for event, hs := range doc.Hooks {
		for _, h := range hs {
			adapter.AddHook(in.Hooks, a.Name(), event, h.Command)
		}
	}
	if _, ok := doc.Servers[mcpName]; ok {
		in.MCP = p
	}
	// all of its wiring is user-level
	in.UserWired = len(in.Hooks) > 0 || in.MCP != ""
	return in
}
