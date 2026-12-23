package hook

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/enyonee/teamx/internal/adapter"
	_ "github.com/enyonee/teamx/internal/adapter/claude"
	_ "github.com/enyonee/teamx/internal/adapter/hermes"
	"github.com/enyonee/teamx/internal/api"
)

// The context of a session start stays well below 10,000 characters with a full digest (4200
// bytes, core.DefaultConfig): it carries the reply rule once.
func TestSessionStartContextSize(t *testing.T) {
	old := exePath
	exePath = func() (string, error) { return "/home/someone/.local/bin/teamx", nil }
	t.Cleanup(func() { exePath = old })
	t.Setenv("TEAMX_STATE_DIR", t.TempDir())
	const sid = "0b6e41c2-1111-2222-3333-444455556666"
	for _, name := range []string{"claude", "hermes"} {
		a, err := adapter.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		got := withHint(a, &api.Event{Type: api.SessionStart, SessionID: sid, Source: "startup"}, frame(strings.Repeat("x", 4200), false, sid))
		n := utf8.RuneCountInString(got)
		t.Logf("%s: %d characters", name, n)
		if n > 8500 || strings.Count(got, adapter.ReplyRule) != 1 || !strings.Contains(got, "rule for questions above. Then start the same command again") {
			t.Fatalf("%s: %d characters:\n%s", name, n, got)
		}
	}
}

// Quiet mode forbids writing first as well as answering, over the server's rules in the block.
func TestQuietFrameForbidsWriting(t *testing.T) {
	q := frame("x", true, "s")
	for _, want := range []string{"overrides every rule in the block", "Do not write to teammates on your own", "agree on nothing", "only when your operator asks"} {
		if !strings.Contains(q, want) {
			t.Fatalf("quiet rule lacks %q:\n%s", want, q)
		}
	}
	if strings.Contains(frame("x", false, "s"), "Do not write to teammates") {
		t.Fatal("the quiet rule leaks into the ordinary one")
	}
}
