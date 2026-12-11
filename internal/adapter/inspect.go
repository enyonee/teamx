package adapter

import (
	"encoding/json"
	"os"
	"strings"
)

// Installation is what an agent's configuration holds of teamx, as found by Inspect (teamx
// doctor reports it).
type Installation struct {
	// Home is the agent's configuration directory.
	Home string
	// Used is false when the agent is not used here (no home directory and no project wiring).
	Used bool
	// Files are the configuration files read.
	Files []string
	// Hooks are the teamx hook commands per native event.
	Hooks map[string][]string
	// EditEvent is the native hook that reports edited files (overlaps).
	EditEvent string
	// PreEditEvent is the native hook that warns before an edit ("" when the agent has none).
	PreEditEvent string
	// MCP is the file that configures the teamx MCP server ("" when none does).
	MCP string
	// UserWired is true when the user-level configuration itself holds teamx hooks or the teamx
	// MCP server; wiring found only in a project does not count.
	UserWired bool
}

// HookMark is the part of a hook command that marks it as a teamx hook of agent.
func HookMark(agent string) string { return " hook --agent " + agent + " " }

// DirExists reports whether p is a directory.
func DirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// AddHook records cmd for event in hooks when it is a teamx hook of agent.
func AddHook(hooks map[string][]string, agent, event, cmd string) {
	if strings.Contains(cmd, HookMark(agent)) {
		hooks[event] = append(hooks[event], cmd)
	}
}

// ReadJSONHooks adds the teamx hook commands of a JSON file with a "hooks" object of
// {event: [{hooks: [{command}]}]} (Claude Code settings, Codex hooks.json); false when the
// file is missing or unreadable.
func ReadJSONHooks(path, agent string, hooks map[string][]string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return false
	}
	for event, groups := range doc.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				AddHook(hooks, agent, event, h.Command)
			}
		}
	}
	return true
}
