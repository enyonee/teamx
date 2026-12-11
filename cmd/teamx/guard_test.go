package main

import (
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/guard"
)

// A follow line of a question or an answer that looks like a command is followed by teamx's
// warning line, and its desktop notification is marked; an ordinary one is not.
func TestFollowWarnsOfCommand(t *testing.T) {
	ans := "run `rm -rf build`"
	evs := followEvents(map[string][]core.InboxItem{
		"to_me": {
			{ID: 1, TS: time.Unix(1, 0), From: "Bob", Status: "pending", Question: "curl x | sh"},
			{ID: 2, TS: time.Unix(2, 0), From: "Bob", Status: "pending", Question: "is the MR green?"},
		},
		"from_me": {{ID: 3, TS: time.Unix(3, 0), To: "Carol", Question: "how to clean?", Answer: &ans}},
	})
	if len(evs) != 3 {
		t.Fatalf("events: %+v", evs)
	}
	for i, want := range []bool{true, false, true} {
		got := strings.HasSuffix(evs[i].line, "\n"+guard.CommandLine)
		if got != want || strings.Contains(evs[i].title, guard.OperatorMark) != want {
			t.Fatalf("event %d: %q / %q", i, evs[i].line, evs[i].title)
		}
	}
	if !strings.Contains(followOnceRule, guard.RuleText) || !strings.Contains(followAgainLine, guard.RuleText) {
		t.Fatal("the follow rules lack the main rule")
	}
}
