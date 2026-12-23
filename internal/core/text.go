package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Go's RE2 \b is ASCII-only, so word boundaries are spelled out to work for Cyrillic too.
const nb = `(?:^|[^\p{L}\p{N}_])` // non-word char or start
const na = `(?:[^\p{L}\p{N}_]|$)` // non-word char or end

// decisionRx: a line starting with a decision label ("Decision:", "Decided:", "Agreed:",
// "Решение:", "Решили:", "Решено:", "Договорились:"; the digest asks for "Decision:") or a
// sentence stating "we decided / agreed ...". A quoted line ("> ...") is not a decision.
var decisionRx = regexp.MustCompile(
	`(?im)^[ \t*_#-]*(?:\*\*)?(?:decision|decided|agreed|решение|решили|решено|договорились)(?:\*\*)?\s*:(?:\*\*)?\s*(.{15,})$` +
		`|^[^\n]*` + nb + `(?:we decided|we agreed|decided to|agreed to|decided not to|agreed not to|решили|договорились)` + na + `[^\n]{10,}$`)

// decisionSkip: meta lines about recording decisions are not decisions themselves.
var decisionSkip = regexp.MustCompile(`(?i)team_remember|recorded|записан|«Decision: …»|"Decision: …"`)

// A negated decision word ("not decided", "не договорились") says nothing was settled. It
// counts only when it is the line's first decision word: "Decided not to merge" and
// "Решили не трогать X" negate the content, not the decision.
const negated = `(?:(?:not|never|\p{L}*n['’]t)\s+(?:(?:yet|been|finally|actually)\s+)*(?:decided|agreed)` +
	`|no\s+decision|не\s+(?:(?:ещё|еще|пока|окончательно)\s+)?(?:договорились|решили|решено))` + na

var (
	negatedRx      = regexp.MustCompile(`(?i)` + nb + negated)
	decisionWordRx = regexp.MustCompile(`(?i)` + nb + `(?:decided|agreed|решили|решено|договорились)` + na)
	// labelRx and labelNegatedRx: after a label only a negation that opens the text counts,
	// so "Decision: show a hint when there is no decision" is still recorded.
	labelRx        = regexp.MustCompile(`(?i)^(?:decision|decided|agreed|решение|решили|решено|договорились)(?:\*\*)?\s*:(?:\*\*)?\s*`)
	labelNegatedRx = regexp.MustCompile(`(?i)^(?:(?:we|have|has|so far|still|мы|пока|ещё|еще|ни о ч[её]м)[\s,]+)*` + negated)
)

func isNegatedDecision(line string) bool {
	if label := labelRx.FindString(line); label != "" {
		return labelNegatedRx.MatchString(line[len(label):])
	}
	loc := negatedRx.FindStringIndex(line)
	return loc != nil && !decisionWordRx.MatchString(line[:loc[0]])
}

var planRx = regexp.MustCompile(`(?is)` + nb + `(?:plan|план)\s*:\s*\n?(.+?)(?:\n\s*\n|$)`)

var wordRx = regexp.MustCompile(`[\p{L}\p{N}_]{3,}`)
var spaceRx = regexp.MustCompile(`\s+`)
var normRx = regexp.MustCompile("[`*_«»\"']")

// clip trims s and cuts it to n runes, marking the cut with an ellipsis.
func clip(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r", ""))
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// tail keeps the last n runes of s.
func tail(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[len(r)-n:])
}

func oneLine(s string, n int) string {
	return clip(spaceRx.ReplaceAllString(s, " "), n)
}

func norm(s string) string {
	return strings.TrimSpace(strings.ToLower(normRx.ReplaceAllString(s, "")))
}

func prefix(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// ago renders a duration relative to now.
func ago(now, t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	d := int(now.Sub(t).Seconds())
	switch {
	case d < 60:
		return fmt.Sprintf("%ds ago", max(d, 0))
	case d < 3600:
		return fmt.Sprintf("%d min ago", d/60)
	case d < 86400:
		return fmt.Sprintf("%d h ago", d/3600)
	}
	return fmt.Sprintf("%d d ago", d/86400)
}

// fenceRx: a line opening or closing a fenced code block.
var fenceRx = regexp.MustCompile("^[ \t]*(?:```|~~~)")

// quoteRx: a quoted line (markdown blockquote), possibly in a list item.
var quoteRx = regexp.MustCompile(`^[ \t*-]*>`)

// prose drops fenced code blocks and quoted lines: decisions quoted or shown in code are not
// decisions of this turn.
func prose(msg string) string {
	var b strings.Builder
	inFence := false
	for _, line := range strings.Split(msg, "\n") {
		if fenceRx.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence || quoteRx.MatchString(line) {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// extractDecisions returns the decision lines found in an assistant message.
func extractDecisions(msg string) []string {
	var out []string
	for _, m := range decisionRx.FindAllString(prose(msg), -1) {
		line := strings.Trim(strings.TrimSpace(m), " -*#>_")
		if line == "" || decisionSkip.MatchString(line) || isNegatedDecision(line) {
			continue
		}
		out = append(out, line)
	}
	return out
}

// planStop ends a plan at a decision line or a "Next:" line.
var planStop = regexp.MustCompile(`(?im)^[\s>*_#-]*(?:\*\*)?(?:decision|решение|next|далее)(?:\*\*)?\s*:`)

// extractPlan returns the plan block in a text, if any: up to a blank line, a decision line
// or a "Next:" line.
func extractPlan(text string) string {
	m := planRx.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	p := m[1]
	if loc := planStop.FindStringIndex(p); loc != nil {
		p = p[:loc[0]]
	}
	return strings.TrimSpace(p)
}

// indent prefixes every line after the first, for multi-line items in a list.
func indent(s, pad string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n"+pad)
}

var urlRx = regexp.MustCompile(`\S+://\S+`)

// asksOperator tells whether a final message ends with a question to the operator: its last
// paragraph (outside code) has a question mark that is not part of a URL.
func asksOperator(msg string) bool {
	paras := strings.Split(strings.TrimSpace(strings.ReplaceAll(prose(msg), "\r", "")), "\n\n")
	for i := len(paras) - 1; i >= 0; i-- {
		p := strings.TrimSpace(paras[i])
		if p == "" {
			continue
		}
		return strings.ContainsAny(urlRx.ReplaceAllString(p, ""), "?？")
	}
	return false
}
