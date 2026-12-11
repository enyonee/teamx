package hook

import "testing"

// The hooks record the agent process they ran under; the MCP server, a child of the same agent,
// finds the latest session of that process, also after a new conversation in it.
func TestAgentSessionFromHooks(t *testing.T) {
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	// the hook runs through a shell (4242) under the agent (pp)
	const pp = 4241
	old := ancestors
	ancestors = func() []int { return []int{4242, pp, 4240} }
	t.Cleanup(func() { ancestors = old })
	if got := AgentSession("claude", pp); got != "" {
		t.Fatalf("nothing recorded: %q", got)
	}
	rememberSession("claude", "s1", "/w")
	if got := AgentSession("claude", pp); got != "s1" {
		t.Fatalf("got %q, want s1", got)
	}
	if got := AgentSession("codex", pp); got != "" {
		t.Fatalf("another agent: %q", got)
	}
	if got := AgentSession("claude", 1); got != "" {
		t.Fatalf("pid 1: %q", got)
	}
	// /clear: a new session in the same process; then back to the first one within a minute
	rememberSession("claude", "s2", "/w")
	if got := AgentSession("claude", pp); got != "s2" {
		t.Fatalf("got %q, want s2", got)
	}
	rememberSession("claude", "s1", "/w")
	if got := AgentSession("claude", pp); got != "s1" {
		t.Fatalf("got %q, want s1 again", got)
	}
	if l := RecentSessions(); len(l) != 2 || len(l[0].PIDs) == 0 || l[0].PIDs[1] != pp {
		t.Fatalf("recorded %+v", l)
	}
}
