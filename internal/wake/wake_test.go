package wake

import "testing"

func TestUp(t *testing.T) {
	for _, x := range []struct {
		agent, text string
		want        bool
	}{
		{"claude", "<task-notification>done</task-notification>", true},
		{"hermes", "[IMPORTANT: Background process proc_1a completed normally (exit code 0).\n]", true},
		{"hermes", "[IMPORTANT: Background process proc_1a matched watch pattern \"x\".\n]", true},
		{"hermes", "[IMPORTANT: 2 background processes completed. Treat these]", true},
		{"hermes", "[IMPORTANT: 2 background processes completed for this session.\n]", true},
		{"hermes", "[IMPORTANT: 3 background process results arrived while this session was busy. x]", true},
		{"hermes", "[IMPORTANT: 2 background subagent delegations completed for this session. x]", true},
		{"hermes", "[IMPORTANT: Watch patterns disabled for process proc_1a]", true},
		{"hermes", "[Background process proc_1a heartbeat #2 — still running]", true},
		{"hermes", "[ASYNC DELEGATION BATCH COMPLETE — d1]", true},
		{"claude", "[IMPORTANT: Background process proc_1a exited (exit code 1).\n]", false},
		{"hermes", "[IMPORTANT: Background process of hiring]", false},
		{"hermes", "see [IMPORTANT: Background process proc_1a exited]", false},
		{"hermes", "[IMPORTANT: The \"x\" skill is auto-loaded.]\n\nfix the test", false},
		{"hermes", "[IMPORTANT: You are running as a scheduled cron job. ]", false},
	} {
		if got := Up(x.agent, x.text); got != x.want {
			t.Errorf("Up(%s, %q) = %v", x.agent, x.text, got)
		}
	}
}
