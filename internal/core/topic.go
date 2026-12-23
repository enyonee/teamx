package core

import (
	"regexp"
	"slices"
	"strings"
)

// What a question or a session is about (see target.go): the cards and merge requests its text
// names and the branch it works on. Plain comparison of whole identifiers, no model:
//
//   - a card is an upper-case prefix and a number (ABC-123); in a branch name any letter case
//     counts (feat/abc-123-title). ABC-95 is not ABC-9500;
//   - a merge request is a link to it, "MR 12", "PR #12" or a bare !123 (three digits or more: a
//     shorter bare number is too often something else). Its number counts within its repository;
//   - a branch counts when the asker works on the same one in the same repository, or when the
//     question names it and the name is distinctive (six characters or more with a separator).

var (
	cardRx = regexp.MustCompile(`(^|[^A-Za-z0-9])([A-Z][A-Z0-9]{1,9})-([0-9]{2,7})`)
	mrURL  = regexp.MustCompile(`https?://([\w.-]+)(?::\d+)?/([\w./-]+?)/(?:-/)?(?:merge_requests|pulls?)/([0-9]{1,7})`)
	mrWord = regexp.MustCompile(`(?i)\b(?:MR|PR)\s*[!#]?([0-9]{1,7})`)
	mrBare = regexp.MustCompile(`(?:^|[^\w!])!([0-9]{3,7})`)
)

// notCards are upper-case names with a number that are no cards.
var notCards = []string{"AES", "CVE", "GPT", "HTTP", "ISO", "MD", "RFC", "RSA", "SHA", "TLS", "UTF", "X86"}

// endsToken reports whether an identifier that ends at s[i] ends there: no more letters or
// digits, and no further "-<digit>" (a date, an advisory number).
func endsToken(s string, i int) bool {
	word := func(c byte) bool {
		return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
	}
	if i >= len(s) {
		return true
	}
	return !word(s[i]) && !(s[i] == '-' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9')
}

// textTopics lists the cards and merge requests a text written in repository repo names.
func textTopics(text, repo string) []string {
	var out []string
	for _, m := range cardRx.FindAllStringSubmatchIndex(text, -1) {
		if prefix := text[m[4]:m[5]]; endsToken(text, m[1]) && !slices.Contains(notCards, prefix) {
			out = append(out, prefix+"-"+text[m[6]:m[7]])
		}
	}
	for _, m := range mrURL.FindAllStringSubmatchIndex(text, -1) {
		if endsToken(text, m[1]) {
			out = append(out, strings.ToLower(text[m[2]:m[3]]+"/"+text[m[4]:m[5]])+"!"+text[m[6]:m[7]])
		}
	}
	for _, rx := range []*regexp.Regexp{mrWord, mrBare} {
		for _, m := range rx.FindAllStringSubmatchIndex(text, -1) {
			if repo != "" && endsToken(text, m[1]) {
				out = append(out, strings.ToLower(repo)+"!"+text[m[2]:m[3]])
			}
		}
	}
	return out
}

// branchTopics lists the cards a branch name carries. "_" separates words there too.
func branchTopics(branch string) []string {
	if trivialTask(branch) {
		return nil
	}
	return textTopics(strings.ReplaceAll(strings.ToUpper(branch), "_", " "), "")
}

// namesBranch reports whether text names the branch as a whole word.
func namesBranch(text, branch string) bool {
	if len(branch) < 6 || trivialTask(branch) || !strings.ContainsAny(branch, "-_/") {
		return false
	}
	ok, _ := regexp.MatchString(`(^|[^\w/-])`+regexp.QuoteMeta(branch)+`($|[^\w/-])`, text)
	return ok
}

// topic is what a question is about: named in its text, and the asking session's work.
type topic struct {
	text, repo, branch string
	named, work        []string
}

func newTopic(question, repo, branch, goal string) topic {
	return topic{text: question, repo: repo, branch: branch, named: textTopics(question, repo),
		work: append(branchTopics(branch), textTopics(goal, repo)...)}
}

// candidate is an open session of the recipient: its work, and the topics of the messages it
// asked or answered.
type candidate struct {
	id, repo, branch string
	work, talked     []string
}

// closeness ranks how close a session is to the topic (0: not at all): what the question names
// goes before the asking session's work, a session's work before its earlier messages, and the
// repository alone comes last.
func (t topic) closeness(c candidate) int {
	common := func(a, b []string) bool {
		return slices.ContainsFunc(a, func(x string) bool { return slices.Contains(b, x) })
	}
	sameRepo := t.repo != "" && t.repo == c.repo
	switch {
	case common(t.named, c.work) || namesBranch(t.text, c.branch):
		return 5
	case common(t.named, c.talked):
		return 4
	case common(t.work, c.work) || (sameRepo && !trivialTask(t.branch) && t.branch == c.branch):
		return 3
	case common(t.work, c.talked):
		return 2
	case sameRepo:
		return 1
	}
	return 0
}

// closest returns the session the question goes to and whether the topic chose it. cs is in
// sessionOrder, which decides between equally close ones.
func (t topic) closest(cs []candidate) (id string, onTopic bool) {
	best := -1
	for _, c := range cs {
		if n := t.closeness(c); n > best {
			id, best = c.id, n
		}
	}
	return id, best > 0
}
