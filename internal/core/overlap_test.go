package core_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
)

func touch(t *testing.T, s *core.Service, sid string, a api.Actor, task string, paths ...string) api.EventResponse {
	t.Helper()
	return ev(t, s, api.Touch, sid, a, func(e *api.Event) { e.Task, e.Paths = task, paths })
}

func has(t *testing.T, what, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Fatalf("%s lacks %q:\n%s", what, w, text)
		}
	}
}

// Two people change the same file: the one who touches it second is told at once, the other
// on the next prompt; each only once. The same person's other session, an ended session and a
// file nobody else touched make no overlap.
func TestOverlapSameFileBothSides(t *testing.T) {
	s := newSvc(t, core.Config{})
	alice2 := alice
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "a2", alice2, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	ev(t, s, api.SessionStart, "c1", api.Actor{Name: "Carol", Email: "carol@example.com"}, nil)
	if r := touch(t, s, "a1", alice, "main", "internal/x.go", "README.md"); r.Context != "" || r.Notice != "" {
		t.Fatalf("first touch: %+v", r)
	}
	if r := touch(t, s, "a2", alice, "main", "internal/x.go"); r.Notice != "" {
		t.Fatalf("own session is no overlap: %+v", r)
	}
	ev(t, s, api.SessionEnd, "c1", api.Actor{Name: "Carol", Email: "carol@example.com"}, nil)
	r := touch(t, s, "b1", bob, "main", "./internal/x.go", "other.go")
	has(t, "notice", r.Notice, "teamx: overlap: Alice (session a1", "task main", "is changing internal/x.go")
	has(t, "context", r.Context, "Overlaps with teammates' live sessions", "Alice (alice@example.com; session a1")
	if strings.Contains(r.Notice, "other.go") || strings.Contains(r.Notice, "README") {
		t.Fatalf("unrelated files: %q", r.Notice)
	}
	// a2 changed internal/x.go too: one line per other session
	if !strings.Contains(r.Notice, "session a2") {
		t.Fatalf("second session of Alice missing: %q", r.Notice)
	}
	if r := touch(t, s, "b1", bob, "main", "internal/x.go"); r.Notice != "" || r.Context != "" {
		t.Fatalf("overlap repeated: %+v", r)
	}
	p := ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "go on" })
	has(t, "alice notice", p.Notice, "teamx: overlap: Bob (session b1", "internal/x.go")
	has(t, "alice context", p.Context, "Overlaps with teammates' live sessions", "Bob (bob@example.com")
	if p := ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Text = "more" }); strings.Contains(p.Notice+p.Context, "overlap") ||
		strings.Contains(p.Context, "Overlaps") {
		t.Fatalf("alice overlap repeated: %+v", p)
	}
	// Carol's session is closed: touching her files later is no overlap
	ev(t, s, api.SessionStart, "c2", api.Actor{Name: "Carol", Email: "carol@example.com"}, nil)
	touch(t, s, "c2", api.Actor{Name: "Carol", Email: "carol@example.com"}, "main", "carol.go")
	ev(t, s, api.SessionEnd, "c2", api.Actor{Name: "Carol", Email: "carol@example.com"}, nil)
	if r := touch(t, s, "b1", bob, "main", "carol.go"); r.Notice != "" {
		t.Fatalf("closed session overlaps: %+v", r)
	}
}

// Live sessions of two people on the same task overlap even without common files; a default
// branch is no task.
func TestOverlapSameTask(t *testing.T) {
	s := newSvc(t, core.Config{})
	task := func(name string) func(*api.Event) { return func(e *api.Event) { e.Task = name } }
	ev(t, s, api.SessionStart, "a1", alice, task("LFS-9030"))
	d := ev(t, s, api.SessionStart, "b1", bob, task("LFS-9030"))
	has(t, "bob digest", d.Context, "Task LFS-9030 is already in work: Alice (alice@example.com) leads it in live session a1")
	if strings.Contains(d.Context, "Overlaps with teammates") {
		t.Fatalf("the task overlap is said twice: %s", d.Context)
	}
	has(t, "bob notice", d.Notice, "teamx: overlap: Alice (session a1, task LFS-9030) works on the same task")
	p := ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Task, e.Text = "LFS-9030", "go" })
	has(t, "alice notice", p.Notice, "Bob (session b1, task LFS-9030) works on the same task")
	if p := ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Task, e.Text = "LFS-9030", "go" }); p.Notice != "" {
		t.Fatalf("repeated: %q", p.Notice)
	}
	// a file overlap with a session already reported for the task is still news
	touch(t, s, "a1", alice, "LFS-9030", "a.go")
	r := touch(t, s, "b1", bob, "LFS-9030", "a.go")
	has(t, "file after task", r.Notice, "is changing a.go")

	ev(t, s, api.SessionStart, "a3", alice, nil) // task main
	if d := ev(t, s, api.SessionStart, "b3", bob, nil); strings.Contains(d.Context, "same task") {
		t.Fatalf("main is a task: %s", d.Context)
	}
}

// A touch delivered late from the client's spool records the files without claiming the
// overlap; the session sees it on its next prompt.
func TestSpooledTouchShownOnNextPrompt(t *testing.T) {
	s := newSvc(t, core.Config{})
	ev(t, s, api.SessionStart, "a1", alice, nil)
	ev(t, s, api.SessionStart, "b1", bob, nil)
	touch(t, s, "a1", alice, "main", "x.go")
	r := ev(t, s, api.Touch, "b1", bob, func(e *api.Event) { e.Paths, e.Source = []string{"x.go"}, "spool" })
	if r.Notice != "" || r.Context != "" {
		t.Fatalf("late touch claimed: %+v", r)
	}
	p := ev(t, s, api.Prompt, "b1", bob, func(e *api.Event) { e.Text = "go" })
	has(t, "next prompt", p.Notice, "Alice (session a1", "x.go")
}

func TestTouchValidation(t *testing.T) {
	s := newSvc(t, core.Config{})
	_, err := s.HandleEvent(ctx, api.Event{Type: api.Touch, SessionID: "a1", Actor: alice, Repo: repo})
	if status(err) != http.StatusBadRequest {
		t.Fatalf("no paths: %v", err)
	}
	// paths are kept inside the repository and deduplicated
	ev(t, s, api.SessionStart, "b1", bob, nil)
	touch(t, s, "b1", bob, "main", "etc/passwd")
	r := touch(t, s, "a1", alice, "main", "../../etc/passwd", "etc//passwd")
	has(t, "cleaned", r.Notice, "is changing etc/passwd")
	if strings.Count(r.Notice, "etc/passwd") != 1 {
		t.Fatalf("duplicate: %q", r.Notice)
	}
}

// A closed session leaves a handoff for its task: the first new session on the task gets it
// in its digest, later ones do not; team_handoff (Handoffs) returns it in full.
func TestHandoffOnSessionEnd(t *testing.T) {
	s := newSvc(t, core.Config{})
	task := func(e *api.Event) { e.Task = "LFS-7" }
	ev(t, s, api.SessionStart, "a1", alice, task)
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) {
		e.Task, e.Text = "LFS-7", "Move billing export to the v2 client\nPlan:\n1. client\n2. retries"
	})
	ev(t, s, api.TurnEnd, "a1", alice, func(e *api.Event) {
		e.Task, e.Text = "LFS-7", "Switched the export to v2; retries remain.\nDecision: keep the v1 client for refunds"
	})
	touch(t, s, "a1", alice, "LFS-7", "billing/export.go", "billing/client.go")
	ev(t, s, api.SessionEnd, "a1", alice, func(e *api.Event) { e.Task, e.Reason = "LFS-7", "exit" })

	d := ev(t, s, api.SessionStart, "b1", bob, task).Context
	has(t, "digest", d, "Handoff: the last session on task LFS-7 (Alice", "team_handoff",
		"goal: Move billing export to the v2 client", "result: Switched the export to v2",
		"plan:", "decisions: Decision: keep the v1 client for refunds", "files changed: billing/client.go, billing/export.go")
	if strings.Index(d, "Handoff:") > strings.Index(d, "Teammates' sessions:") {
		t.Fatalf("handoff after the teammates: %s", d)
	}
	if d := ev(t, s, api.SessionStart, "c1", api.Actor{Name: "Carol", Email: "carol@example.com"}, task).Context; strings.Contains(d, "Handoff:") {
		t.Fatalf("handoff given twice: %s", d)
	}
	// the same person later: the handoff of the latest closed session, if not yet received
	ev(t, s, api.SessionEnd, "b1", bob, task) // left nothing: no handoff
	if d := ev(t, s, api.SessionStart, "a2", alice, task).Context; strings.Contains(d, "Handoff:") {
		t.Fatalf("already received: %s", d)
	}
	hs, err := s.Handoffs(ctx, repo, "LFS-7")
	if err != nil || len(hs.Handoffs) != 1 {
		t.Fatalf("%+v %v", hs, err)
	}
	h := hs.Handoffs[0]
	if h.User != "Alice" || h.Session != "a1" || len(h.Files) != 2 || len(h.Decisions) != 1 || !strings.Contains(h.Plan, "retries") {
		t.Fatalf("%+v", h)
	}
	if hs, _ := s.Handoffs(ctx, "", "LFS-7"); len(hs.Handoffs) != 1 {
		t.Fatalf("all repositories: %+v", hs)
	}
	if _, err := s.Handoffs(ctx, repo, ""); status(err) != http.StatusBadRequest {
		t.Fatalf("no task: %v", err)
	}
	// a default branch keeps no handoff
	ev(t, s, api.Prompt, "m1", alice, func(e *api.Event) { e.Text = "something on main" })
	ev(t, s, api.SessionEnd, "m1", alice, nil)
	if hs, _ := s.Handoffs(ctx, repo, "main"); len(hs.Handoffs) != 0 {
		t.Fatalf("main handoff: %+v", hs)
	}
}

// A session closed by the idle sweep leaves its handoff too.
func TestHandoffOnIdleClose(t *testing.T) {
	s := newSvc(t, core.Config{SessionIdle: time.Millisecond})
	ev(t, s, api.Prompt, "a1", alice, func(e *api.Event) { e.Task, e.Text = "LFS-8", "Fix the flaky export test" })
	time.Sleep(20 * time.Millisecond)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	d := ev(t, s, api.SessionStart, "b1", bob, func(e *api.Event) { e.Task = "LFS-8" }).Context
	has(t, "digest", d, "Handoff: the last session on task LFS-8 (Alice", "goal: Fix the flaky export test")
}
