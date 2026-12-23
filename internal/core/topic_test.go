package core

import (
	"slices"
	"testing"
)

func TestTopics(t *testing.T) {
	const r = "git.example.com/a/b"
	for text, want := range map[string][]string{
		"is ABC-95 done?":                 {"ABC-95"},
		"ABC-9500, ABC-95.":               {"ABC-9500", "ABC-95"},
		"https://plane.example/x/ABC-12/": {"ABC-12"},
		"UTF-16, X86-64, SHA-256, CVE-2026-1234, RFC-7231, X-1, step-100, ABC-12x, ABC-2026-12-23":       nil,
		"port 8080, line 12, 404, #12, !5, a!=100, wow!!123":                                             nil,
		"MR 12 and pr #7, see !90001":                                                                    {r + "!12", r + "!7", r + "!90001"},
		"https://git.example.com:443/C/D/-/merge_requests/3#note https://github.com/o/r.x/pull/44/files": {"git.example.com/c/d!3", "github.com/o/r.x!44"},
	} {
		got := textTopics(text, r)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
	if got := textTopics("!90001 MR 5", ""); got != nil {
		t.Errorf("a number without a repository: %v", got)
	}
	for branch, want := range map[string]string{"feat/abc-123-title": "ABC-123", "fix_abc-12_x": "ABC-12", "main": "", "backup-20261223": ""} {
		if got := branchTopics(branch); (want == "" && got != nil) || (want != "" && !slices.Equal(got, []string{want})) {
			t.Errorf("branch %s: %v, want %q", branch, got, want)
		}
	}
	for q, want := range map[string]bool{"what about feat/x-1?": true, "what about feat/x-12?": false, "my-feat/x-1": false} {
		if namesBranch(q, "feat/x-1") != want {
			t.Errorf("names the branch: %q", q)
		}
	}
	if namesBranch("the tests are red", "tests") {
		t.Error("an ordinary word is taken for a branch")
	}
}
