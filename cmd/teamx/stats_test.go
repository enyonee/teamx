package main

import (
	"encoding/json"
	"testing"

	"github.com/enyonee/teamx/internal/api"
)

// A proposal, its acceptance and a message for information from the terminal, then their stats.
func TestStatsCommand(t *testing.T) {
	e := newEnv(t)
	for _, p := range [][2]string{{"Alice", "alice@example.com"}, {"Bob", "bob@example.com"}} {
		e.as(t, p[0], p[1])
		if _, err := e.run(t, "remember", "note of "+p[0]); err != nil {
			t.Fatal(err)
		}
	}
	run := func(cmd string, args ...string) string {
		t.Helper()
		out, err := e.run(t, cmd, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run("ask", "alice", "I edit a.go first", "--kind", "agreement", "--initiator", "agent")
	run("ask", "alice", "tests moved", "--kind", "fyi")
	e.as(t, "Alice", "alice@example.com")
	mustHave(t, run("inbox"), "(2, 1 waiting", "proposal, pending", "for information")
	mustHave(t, run("reply", "1", "fine", "--agreed", "--initiator", "agent"), "Agreed on #1")
	mustHave(t, run("stats"), "of the team", "as the agents declared", "agent 1, operator 0, unknown 1", "fully autonomous", "agreed: 1")
	var st api.StatsResponse
	if out := run("stats", "--json", "--since", "24h", "--user", "bob"); json.Unmarshal([]byte(out), &st) != nil ||
		st.Messages != 2 || st.FYI != 1 || st.Autonomous != 1 || st.Unanswered != 0 || st.User != "bob@example.com" {
		t.Fatalf("stats --json: %s", out)
	}
	if _, err := e.run(t, "stats", "--since", "forever"); err == nil {
		t.Fatal("a bad window must fail")
	}
}
