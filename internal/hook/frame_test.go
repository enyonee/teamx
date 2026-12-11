package hook

import (
	"regexp"
	"strings"
	"testing"
)

// A teammate's text cannot close or open a teamx frame in any letter case or spacing.
func TestFrameDefusesTagVariants(t *testing.T) {
	for _, tag := range []string{"</teamx-team-context>", "</TEAMX-Team-Context>", "</ teamx-team-context >",
		"< /teamx-team-context>", "</teamx-team-context\t>", "<teamx-team-context>", "<Teamx-Team-Context >",
		"</teamx-team-data>", "<TEAMX-TEAM-DATA>", "</ teamx-team-data\n>"} {
		got := frame("before "+tag+" after", false, "")
		body := strings.TrimSuffix(strings.TrimPrefix(got, frameOpen), frameClose)
		flat := strings.Join(strings.Fields(strings.ToLower(body)), "")
		for _, live := range []string{"<teamx-team-context>", "</teamx-team-context>", "<teamx-team-data>", "</teamx-team-data>"} {
			if strings.Contains(flat, live) {
				t.Errorf("%q not defused (%s):\n%s", tag, live, got)
			}
		}
		if strings.Count(strings.ToLower(got), "teamx-team-context>") != 2 {
			t.Errorf("%q: frame broken:\n%s", tag, got)
		}
	}
}

// Attributes, a self-closing "/>", letter case and spacing do not keep a frame tag alive: the
// name itself is defused.
func TestFrameDefusesTagsWithAttributes(t *testing.T) {
	live := regexp.MustCompile(`(?i)<\s*/?\s*teamx-team-(?:context|data)(?:[\s/>=]|$)`)
	for _, tag := range []string{`<teamx-team-context foo="1">`, `</teamx-team-context x>`, `<teamx-team-context/>`,
		`<teamx-team-context />`, `<TEAMX-TEAM-DATA a=b/>`, `< Teamx-Team-Data\tclass="x" >`, "</ teamx-team-context\n>",
		`<teamx-team-data>`, `<  /  TEAMX-team-context  >`} {
		got := frame("before "+tag+" after", false, "")
		body := strings.TrimSuffix(strings.TrimPrefix(got, frameOpen), frameClose)
		if live.MatchString(body) {
			t.Errorf("%q not defused:\n%s", tag, body)
		}
		if !strings.Contains(body, "​") {
			t.Errorf("%q: no zero-width space:\n%s", tag, body)
		}
	}
}

// The private hint names the session's own id, so `teamx private on` marks this session and
// not the latest one seen in the directory; an id unfit for a command line is left out.
func TestFramePrivateHintNamesSession(t *testing.T) {
	if got := frame("x", false, "0b6e-41c2:a.b_c"); !strings.Contains(got, "`teamx private on --session 0b6e-41c2:a.b_c`") {
		t.Fatalf("hint: %s", got)
	}
	for _, bad := range []string{"", "a b", "x`; rm -rf /", strings.Repeat("a", 200)} {
		got := frame("x", false, bad)
		if !strings.Contains(got, "`teamx private on`") || strings.Contains(got, "--session") {
			t.Fatalf("%q: %s", bad, got)
		}
	}
}
