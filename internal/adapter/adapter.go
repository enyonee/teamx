// Package adapter defines how an agent (Claude Code, Codex, Hermes, ...) plugs into teamx.
//
// The core only knows neutral events (api.Event). An adapter translates its agent's native
// hook input into a neutral event, renders the server's answer back into the agent's native
// hook output, and wires the hooks and the MCP server into the agent's configuration.
package adapter

import (
	"fmt"
	"sort"
	"sync"

	"github.com/enyonee/teamx/internal/api"
)

// Adapter is one agent integration.
type Adapter interface {
	// Name is the --agent value, e.g. "claude".
	Name() string
	// NativeEvents lists the native hook event names the adapter handles.
	NativeEvents() []string
	// Parse turns a native hook input into a neutral event. It fills Type, SessionID, Cwd and
	// the payload fields; the runner fills Actor, Repo, Task and EventID. A nil event (and nil
	// error) means the input is not team-relevant and is dropped.
	Parse(native string, input []byte) (*api.Event, error)
	// Render turns the server's answer into the bytes the agent expects on stdout (nil for none).
	Render(native string, resp api.EventResponse) []byte
	// Observer reports that the hook for native cannot show the server's answer to the agent
	// (Render returns nil for it whatever the answer): a touch from such a hook is recorded
	// without claiming overlaps, which reach the session on its next prompt.
	Observer(native string) bool
	// Install wires hooks and the MCP server into the agent's configuration; it is idempotent
	// and returns human-readable lines describing what changed.
	Install(opts InstallOptions) ([]string, error)
	// Uninstall removes exactly what Install added.
	Uninstall(opts InstallOptions) ([]string, error)
	// Inspect reports what the agent's configuration holds of teamx, at user level and in the
	// project directory projectDir; it only reads.
	Inspect(projectDir string) Installation
}

// InstallOptions configure Install/Uninstall.
type InstallOptions struct {
	Scope      string // user | project
	ProjectDir string // project scope: the project root (default: current directory)
	Binary     string // absolute path of the teamx binary written into hook/MCP commands
	DryRun     bool
}

var (
	mu       sync.RWMutex
	registry = map[string]Adapter{}
)

// Register adds an adapter; adapters register themselves from init.
func Register(a Adapter) {
	mu.Lock()
	defer mu.Unlock()
	registry[a.Name()] = a
}

// Get returns the adapter for an agent name.
func Get(name string) (Adapter, error) {
	mu.RLock()
	defer mu.RUnlock()
	if a, ok := registry[name]; ok {
		return a, nil
	}
	return nil, fmt.Errorf("unknown agent %q (known: %v)", name, namesLocked())
}

// Names lists registered agent names.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	return namesLocked()
}

func namesLocked() []string {
	var out []string
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// MultiParser is implemented by adapters whose single native hook stands for several neutral
// events (e.g. Hermes: the first pre_llm_call of a session is both session_start and prompt,
// because its on_session_start hook cannot inject context). The runner sends the events in
// order and joins the contexts of the answers before Render.
type MultiParser interface {
	ParseAll(native string, input []byte) ([]*api.Event, error)
}

// SessionHinter is implemented by adapters that add teamx's own instruction to the context of
// a session start, outside the teammates' data block. source is the native start source
// (Claude Code: startup, resume, clear, compact); exe is the teamx binary rendered for a command
// line; session is the session id when it is safe to put on a command line, else "". An empty
// hint adds nothing.
type SessionHinter interface {
	SessionHint(source, exe, session string) string
}

// Deferrer is implemented by adapters whose agent gives some hooks too little time to talk to
// the server (Codex kills SessionEnd hooks after 1–3 s). For those events the runner writes
// the event to the local spool and delivers it from a detached background process.
type Deferrer interface {
	Deferred(native string) bool
}
