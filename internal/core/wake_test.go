package core_test

import (
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
)

// hermesWoke is what Hermes puts in as the user's message when a background command exits.
const hermesWoke = "[IMPORTANT: Background process proc_92f3cffc3d97 completed normally (exit code 0).\n" +
	"Command: teamx inbox --follow --once --session s1\nOutput:\nteamx: question to you]"

var hermesAlice = api.Actor{Name: "Alice", Email: "alice@example.com", Host: "srv", Agent: "hermes"}

func say(t *testing.T, s *core.Service, sid, text string) api.EventResponse {
	t.Helper()
	return ev(t, s, api.Prompt, sid, hermesAlice, func(e *api.Event) { e.Text = text })
}

// A Hermes session woken by its background command is not the one its operator used last: a
// question it has not shown moves on from it when it sleeps.
func TestHermesWakeUpLeavesLastSession(t *testing.T) {
	pool := testpg.Pool(t)
	s := core.New(pool, core.Config{})
	startAt(t, s, "s1", hermesAlice, repo, "feat/abc-101-currency")
	say(t, s, "s1", "add currency")
	time.Sleep(10 * time.Millisecond)
	startAt(t, s, "s2", hermesAlice, otherRepo, "feat/abc-202-limits")
	say(t, s, "s2", "raise the limit")
	time.Sleep(10 * time.Millisecond)
	say(t, s, "s1", hermesWoke)
	id := askQ(t, s, api.AskRequest{Question: "ABC-101: what is the default?"})
	if got, _ := targetOf(t, s, "alice@example.com", id); got != "s1" {
		t.Fatalf("addressee %q, want s1 (on the topic)", got)
	}
	exec(t, pool, "UPDATE inbox SET ts=ts-interval '16 minutes', routed_at=routed_at-interval '16 minutes' WHERE id=$1", id)
	inboxOf(t, s, "alice@example.com", "s2")
	if got, _ := targetOf(t, s, "alice@example.com", id); got != "s2" {
		t.Fatalf("16 minutes later the question is with %q, want s2", got)
	}
}

// The reminder waits for a message of the operator: a Hermes wake-up does not spend it, and a
// message that only talks about background processes is the operator's.
func TestHermesWakeUpKeepsReminder(t *testing.T) {
	for _, typed := range []string{
		"what next?",
		"[IMPORTANT: Background process of hiring] what next?",
		"why does Hermes say [IMPORTANT: Background process proc_1 exited]?",
	} {
		t.Run(typed, func(t *testing.T) {
			pool := testpg.Pool(t)
			s := core.New(pool, core.Config{})
			startAt(t, s, "s1", hermesAlice, repo, "main")
			say(t, s, "s1", "work")
			id := askQ(t, s, api.AskRequest{Question: "move the release?"})
			say(t, s, "s1", "what is new?")
			exec(t, pool, "UPDATE inbox SET ts=ts-interval '125 minutes', delivered_at=delivered_at-interval '125 minutes' WHERE id=$1", id)
			if c := say(t, s, "s1", hermesWoke).Context; strings.Contains(c, "the only reminder") {
				t.Fatalf("reminder spent on a wake-up: %s", c)
			}
			if c := say(t, s, "s1", typed).Context; !strings.Contains(c, "the only reminder") {
				t.Fatalf("no reminder for a typed message: %q", c)
			}
		})
	}
}
