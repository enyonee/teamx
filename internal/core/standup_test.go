package core_test

import (
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
)

func TestParseSince(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 24 * time.Hour, "90m": 90 * time.Minute, "24h": 24 * time.Hour,
		"7d": 7 * 24 * time.Hour, "2w": 14 * 24 * time.Hour, "1h30m": 90 * time.Minute} {
		if got, err := core.ParseSince(in); err != nil || got != want {
			t.Errorf("ParseSince(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"30s", "soon", "0h", "-5h", "31d", "d"} {
		if _, err := core.ParseSince(bad); err == nil || core.StatusOf(err) != 400 {
			t.Errorf("ParseSince(%q) = %v, want a 400", bad, err)
		}
	}
}

func TestStandup(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "Move the store to pgx"; e.Task = "T-1" })
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Text = "Done with the schema.\nDecision: use pgx v5 for the store layer"
		e.Task = "T-1"
	})
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "Fix the login page" })
	ev(t, s, api.SessionStart, "b2", bob, func(e *api.Event) { e.Repo = "github.com/acme/other" })
	if _, err := s.Remember(ctx, api.RememberRequest{Actor: bob, Repo: repo, Kind: "lesson", Text: "login tokens expire in 5 minutes"}); err != nil {
		t.Fatal(err)
	}
	ask, err := s.Ask(ctx, api.AskRequest{Actor: bob, ToUser: "alice", Question: "which driver does the store use?", Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reply(ctx, api.ReplyRequest{Actor: alice, QuestionID: ask.QuestionID, Answer: "pgx v5"}); err != nil {
		t.Fatal(err)
	}

	got, err := s.Standup(ctx, 24*time.Hour, repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.People) != 2 {
		t.Fatalf("people: %+v", got.People)
	}
	by := map[string]api.StandupPerson{}
	for _, p := range got.People {
		by[p.UserKey] = p
	}
	a, b := by["alice@example.com"], by["bob@example.com"]
	if len(a.Sessions) != 1 || a.Sessions[0].Goal != "Move the store to pgx" || !strings.Contains(a.Sessions[0].Result, "Done with the schema") ||
		a.Sessions[0].Task != "" || len(a.Tasks) != 0 {
		t.Fatalf("alice sessions: %+v", a)
	}
	if len(a.Decisions) != 1 || !strings.Contains(a.Decisions[0].Text, "use pgx v5") {
		t.Fatalf("alice decisions: %+v", a.Decisions)
	}
	if len(a.Answered) != 1 || a.Answered[0].Answer != "pgx v5" || a.Answered[0].Other == "" {
		t.Fatalf("alice answered: %+v", a.Answered)
	}
	if len(b.Sessions) != 1 { // b2 is in another repository: filtered out
		t.Fatalf("bob sessions in the repo filter: %+v", b.Sessions)
	}
	if len(b.Decisions) != 1 || b.Decisions[0].Kind != "lesson" {
		t.Fatalf("bob decisions: %+v", b.Decisions)
	}
	if len(b.Asked) != 1 || b.Asked[0].Status != "answered" || b.Asked[0].Answer != "pgx v5" {
		t.Fatalf("bob asked: %+v", b.Asked)
	}

	// all repositories: bob has two sessions; user filter keeps one person
	all, err := s.Standup(ctx, time.Hour, "", "bob")
	if err != nil || len(all.People) != 1 || len(all.People[0].Sessions) != 2 {
		t.Fatalf("bob across repos: %+v %v", all, err)
	}
	if _, err := s.Standup(ctx, time.Hour, "", "nobody"); core.StatusOf(err) != 404 {
		t.Fatalf("unknown user: %v", err)
	}
	// a window that excludes everything
	old, err := s.Standup(ctx, time.Nanosecond, repo, "")
	if err != nil || len(old.People) != 0 {
		t.Fatalf("empty window: %+v %v", old, err)
	}
}

func TestFeedTail(t *testing.T) {
	s := newSvc(t, core.Config{})
	for i, sid := range []string{"a1", "a2", "a3"} {
		_ = i
		ev(t, s, api.SessionStart, sid, alice, nil)
	}
	feedUntil(t, s, repo, func(f []core.FeedItem) bool { return len(f) == 3 })
	tail, err := s.FeedTail(ctx, repo, 2)
	if err != nil || len(tail) != 2 || tail[0].ID >= tail[1].ID {
		t.Fatalf("tail: %+v %v", tail, err)
	}
	feed, _ := s.Feed(ctx, repo, tail[1].ID, 10)
	if len(feed) != 0 {
		t.Fatalf("nothing should follow the tail: %+v", feed)
	}
	if none, err := s.FeedTail(ctx, "no/such/repo", 5); err != nil || len(none) != 0 {
		t.Fatalf("empty tail: %+v %v", none, err)
	}
}
