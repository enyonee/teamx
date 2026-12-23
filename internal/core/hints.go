package core

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/redact"
	"github.com/enyonee/teamx/internal/wake"
	"github.com/jackc/pgx/v5"
)

// Hints: a message the person typed brings up to HintConfig.Max current decisions of the
// repository that are about the same thing, into the teamx block of that prompt.
//
// What is close is decided by the text of the prompt; the session card (goal, plan, branch) only
// supports it, so that an unrelated question in a long session brings nothing. Decisions that name
// a card or merge request the prompt names go first. With embeddings the measure is the cosine
// distance, and words count only for decisions not embedded yet; without them, or while the API is
// slow, it is the share of common words. Either way there is a floor and an allowance from the best
// match: when nothing is close, nothing is shown.
//
// A session is shown a decision once: here, in its digest, or as news of the feed
// (knowledge_seen). As with the rest of the block, a resumed or compacted session does not get it
// again; a new session does. An edited decision may be shown again.
//
// The search runs before the event's transaction, on its own connection, and never fails the hook.

// HintConfig tunes the hints and the similar decisions of Remember. Zero fields take defaults.
type HintConfig struct {
	// Max decisions per prompt; negative: no hints
	Max int
	// Distance is the floor: a decision at this cosine distance or farther is not close; Margin the
	// allowance from the closest one
	Distance, Margin float64
	// Share is the floor of the search by words: the share of common words, 0 to 1
	Share float64
	// Wait bounds the embedding of a prompt; an API that keeps failing or being slower is left alone
	// for a while (embedPause)
	Wait time.Duration
	// Total bounds the whole search for one prompt, Wait included: the hook gives up after 3 s, and
	// the event itself still has to be recorded. The last hintSearch of it is for the database
	Total time.Duration
}

func (c HintConfig) withDefaults() HintConfig {
	if c.Max == 0 {
		c.Max = 3
	}
	// chosen with cmd/teamx-hints on made-up data; Distance and Margin for text-embedding-3-small
	if c.Distance <= 0 {
		c.Distance = 0.6
	}
	if c.Margin <= 0 {
		c.Margin = 0.05
	}
	if c.Share <= 0 {
		c.Share = 0.2
	}
	if c.Wait <= 0 {
		c.Wait = time.Second
	}
	if c.Total <= 0 {
		c.Total = 2 * time.Second
	}
	return c
}

const (
	hintMinRunes = 15 // "yes", "go on": nothing to search for
	hintRunes    = 300
	// hintTextRunes of a prompt are searched for, hintTopics cards and merge requests at most: a
	// pasted log may name thousands
	hintTextRunes = 2000
	hintTopics    = 20
	hintSearch    = 500 * time.Millisecond
	// hintFailures of the embedding API in a row turn it off on the hook path for hintPause
	hintFailures = 3
	hintPause    = time.Minute
	// hintSpare: more candidates than shown, for those the block turns out to show already
	hintSpare = 6
	// cardWeight is the part of the session card in the closeness of a decision
	cardWeight = 0.3
	// hintWordsMargin is the allowance from the best match by words, as a share of it
	hintWordsMargin = 0.6
	hintCandidates  = 60
	digestDecisions = 3
	seenRetention   = 90 * 24 * time.Hour
)

// closeQuery is what decisions are compared with.
type closeQuery struct {
	text, card    string
	repo, session string // session: leave out what it recorded or was shown ("": nothing)
	exclude       int64
	vecs          [][]float32 // of text and, when there is one, card; nil: compare by words
	n             int
}

// embedPause stops embedding on the hook path for hintPause after hintFailures failures in a row.
type embedPause struct {
	mu    sync.Mutex
	fails int
	until time.Time
}

func (p *embedPause) on() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.until)
}

// done counts the outcome of a call and reports whether it started a pause. Calls that were under
// way when the pause began do not count.
func (p *embedPause) done(ok bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ok {
		p.fails = 0
		return false
	}
	if time.Now().Before(p.until) {
		return false
	}
	if p.fails++; p.fails < hintFailures {
		return false
	}
	p.fails, p.until = 0, time.Now().Add(hintPause)
	return true
}

// embedSoon embeds texts within wait. A failure or a slow API returns nil; after several in a row
// the API is not called for a while, so that not every prompt waits. short: wait is less than the API
// is normally given, so running out of it says nothing about the API.
func (s *Service) embedSoon(ctx context.Context, wait time.Duration, short bool, texts ...string) [][]float32 {
	if !s.cfg.Embed.enabled() || s.pause.on() || s.vectorSchema(ctx) == "" {
		return nil
	}
	ectx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	vecs, err := s.embed(ectx, texts)
	if err != nil {
		// not a client that went away
		if ctx.Err() == nil && !(short && ectx.Err() != nil) && s.pause.done(false) {
			slog.Warn("teamx: prompt embeddings keep failing or being slow: hints search by words for a while",
				"err", err, "wait", wait, "failures", hintFailures, "pause", hintPause)
		}
		return nil
	}
	s.pause.done(true)
	return vecs
}

// hints finds the decisions to show with a prompt event, closest first; nil when it is no message
// of a person, too short, or nothing is close. It takes HintConfig.Total at most.
func (s *Service) hints(client context.Context, ev *api.Event) []int64 {
	text := strings.TrimSpace(redact.String(ev.Text))
	if ev.Type != api.Prompt || s.cfg.Hints.Max < 0 || len([]rune(text)) < hintMinRunes ||
		wake.Up(ev.Actor.Agent, text) || strings.HasPrefix(text, cronPrefix) {
		return nil
	}
	deadline := time.Now().Add(s.cfg.Hints.Total)
	ctx, cancel := context.WithDeadline(client, deadline)
	defer cancel()
	q := closeQuery{text: hintText(text), repo: ev.Repo, session: clip(ev.SessionID, 128), n: s.cfg.Hints.Max + hintSpare}
	var goal, plan, task, kind string
	var any bool
	// no candidates: no call of the embedding API
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(s.goal, ''), COALESCE(s.plan, ''), COALESCE(s.task, $3), COALESCE(s.kind, ''), COALESCE(s.repo, $2),
		EXISTS (SELECT 1 FROM knowledge WHERE repo=COALESCE(s.repo, $2) AND `+knowledgeActive+`)
		FROM (SELECT 1) one LEFT JOIN sessions s ON s.id=$1`, q.session, ev.Repo, ev.Task).Scan(&goal, &plan, &task, &kind, &q.repo, &any)
	if err != nil || !any || kind == "cron" {
		return nil
	}
	if trivialTask(task) {
		task = ""
	}
	q.card = strings.TrimSpace(strings.Join([]string{goal, plan, task}, "\n"))
	texts := []string{embedText(q.text)}
	if q.card != "" {
		texts = append(texts, embedText(q.card))
	}
	if wait := min(s.cfg.Hints.Wait, time.Until(deadline)-hintSearch); wait > 0 {
		// the database took the rest of the time. When Wait does not fit into Total at all, the
		// first query always takes a little of it: that is no short wait
		short := wait < min(s.cfg.Hints.Wait, (s.cfg.Hints.Total-hintSearch)*9/10)
		q.vecs = s.embedSoon(ctx, wait, short, texts...)
	}
	ds, err := s.closest(ctx, q)
	if err != nil {
		if client.Err() == nil {
			slog.Warn("teamx: hints failed", "err", err)
		}
		return nil
	}
	ids := make([]int64, len(ds))
	for i, d := range ds {
		ids[i] = d.ID
	}
	return ids
}

// hintText is the part of a prompt that is searched for: its beginning, without a word cut in two
// (half a card number is another card).
func hintText(text string) string {
	r := []rune(text)
	if len(r) <= hintTextRunes {
		return text
	}
	inWord := func(c rune) bool {
		return unicode.IsLetter(c) || unicode.IsDigit(c) || strings.ContainsRune("-_!#/", c)
	}
	head := string(r[:hintTextRunes])
	if inWord(r[hintTextRunes]) {
		if cut := strings.TrimRightFunc(head, inWord); cut != "" {
			head = cut
		}
	}
	return head
}

// hintNamed lists the different cards and merge requests a text names, hintTopics at most.
func hintNamed(text, repo string) []string {
	var out []string
	for _, t := range textTopics(text, repo) {
		if len(out) == hintTopics {
			break
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// similar lists the current decisions of a repository close to text, leaving out one.
func (s *Service) similar(ctx context.Context, text, repo string, except int64) []*decision {
	ds, err := s.closest(ctx, closeQuery{text: text, repo: repo, exclude: except, n: similarShown,
		vecs: s.embedSoon(ctx, queryEmbedTimeout, false, embedText(text))})
	if err != nil {
		slog.Warn("teamx: similar decisions not found", "err", err)
	}
	return ds
}

// closest returns the current decisions close to q: those that name a card or merge request of
// the text first, then the closest.
func (s *Service) closest(ctx context.Context, q closeQuery) ([]*decision, error) {
	named := hintNamed(q.text, q.repo)
	words, card := hintWords(q.text), hintWords(q.card)
	like := []string{}
	for _, t := range named {
		if i := strings.LastIndex(t, "!"); i >= 0 {
			t = t[i+1:] // a merge request: its number, checked below
		}
		like = append(like, "%"+t+"%")
	}
	// rows that may be shown; $1 repository, $2 session, $3 the excluded one
	const from = ` repo=$1 AND ` + knowledgeActive + ` AND id<>$3 AND ($2='' OR (session_id<>$2
		AND NOT EXISTS (SELECT 1 FROM knowledge_seen v WHERE v.session_id=$2 AND v.knowledge_id=knowledge.id)))`
	embedded := "false"
	if q.vecs != nil {
		embedded = "embedding IS NOT NULL"
	}
	type cand struct {
		*decision
		embedded bool
		score    float64 // the higher the closer
	}
	read := func(rows pgx.Rows, err error) ([]cand, error) {
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
			c := cand{decision: &decision{}}
			d := c.decision
			err := r.Scan(&d.ID, &d.TS, &d.UserKey, &d.User, &d.Repo, &d.Task, &d.SessionID, &d.Kind, &d.Text, &d.Key,
				&d.DuplicateOf, &d.SupersededBy, &d.Hidden, &c.embedded, &c.score)
			return c, err
		})
	}
	var literal, near []cand
	if len(words) > 0 || len(named) > 0 {
		tsq := "''"
		if len(words) > 0 {
			tsq = tsquery(words, " | ")
		}
		// plan per call: see search
		byWords, err := read(s.pool.Query(ctx, `SELECT `+decisionCols+`, `+embedded+`, 0::float8 FROM knowledge WHERE `+from+`
			AND (tsv @@ $4::tsquery OR text ILIKE ANY($5) OR task ILIKE ANY($5))
			ORDER BY (text ILIKE ANY($5) OR task ILIKE ANY($5)) DESC, ts_rank(tsv, $4::tsquery) DESC, id DESC LIMIT $6`,
			pgx.QueryExecModeExec, q.repo, q.session, q.exclude, tsq, like, hintCandidates))
		if err != nil {
			return nil, err
		}
		for _, c := range byWords {
			c.score = wordScore(words, card, hintWords(c.Text))
			if len(named) > 0 && names(c.decision, q.repo, named) {
				literal = append(literal, c)
			} else if !c.embedded && c.score >= s.cfg.Hints.Share {
				near = append(near, c)
			}
		}
		near = withinMargin(near, func(c cand) float64 { return c.score }, func(best float64) float64 { return best * hintWordsMargin })
	}
	if q.vecs != nil {
		vs := s.vectorSchema(ctx)
		// the vectors are read once, not per row
		dist := func(col string) string { return `(embedding OPERATOR(` + vs + `.<=>) (SELECT ` + col + ` FROM q))` }
		d, card := dist("t"), ""
		if len(q.vecs) > 1 {
			d = fmt.Sprintf("LEAST(%[1]s, %[3]g * %[1]s + %[4]g * %[2]s)", d, dist("c"), 1-cardWeight, cardWeight)
			card = vecText(q.vecs[1])
		}
		// compared exactly, not through the approximate index: a small repository is not missed
		byMeaning, err := read(s.pool.Query(ctx, `WITH q AS MATERIALIZED (SELECT $4::text::`+vs+`.vector AS t, NULLIF($6::text, '')::`+vs+`.vector AS c)
			SELECT * FROM (SELECT `+decisionCols+`, true, 1 - `+d+` AS score FROM knowledge
			WHERE `+from+` AND embedding IS NOT NULL) k ORDER BY score DESC LIMIT $5`,
			q.repo, q.session, q.exclude, vecText(q.vecs[0]), q.n+len(literal), card))
		if err != nil {
			return nil, err
		}
		floor := 1 - s.cfg.Hints.Distance
		byMeaning = slices.DeleteFunc(byMeaning, func(c cand) bool { return !(c.score > floor) })
		byMeaning = withinMargin(byMeaning, func(c cand) float64 { return c.score }, func(best float64) float64 { return best - s.cfg.Hints.Margin })
		near = append(byMeaning, near...) // not embedded yet: recorded seconds ago
	}
	slices.SortStableFunc(literal, func(a, b cand) int {
		if a.score != b.score {
			return cmpDesc(a.score, b.score)
		}
		return int(b.ID - a.ID)
	})
	var out []*decision
	for _, c := range append(literal, near...) {
		if len(out) < q.n && !slices.ContainsFunc(out, func(d *decision) bool { return d.ID == c.ID }) {
			out = append(out, c.decision)
		}
	}
	return out, nil
}

// names reports whether a decision names one of the cards or merge requests topics.
func names(d *decision, repo string, topics []string) bool {
	own := append(textTopics(d.Text, repo), branchTopics(d.Task)...)
	return slices.ContainsFunc(topics, func(t string) bool { return slices.Contains(own, t) })
}

func cmpDesc(a, b float64) int {
	if a > b {
		return -1
	}
	return 1
}

// withinMargin sorts by score, the highest first, and drops what is below the allowance.
func withinMargin[T any](xs []T, score func(T) float64, allowed func(best float64) float64) []T {
	slices.SortStableFunc(xs, func(a, b T) int {
		if score(a) == score(b) {
			return 0
		}
		return cmpDesc(score(a), score(b))
	})
	if len(xs) == 0 {
		return xs
	}
	least := allowed(score(xs[0]))
	return slices.DeleteFunc(xs, func(x T) bool { return score(x) < least })
}

var hintWordRx = regexp.MustCompile(`[\p{L}\p{N}]{3,}`)

// hintStop are words that say nothing about the topic.
var hintStop = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`the and for are was were not you your our this that these those with from into over under
		what which who whom when where why how can could should would will shall may might must does did done has have had its
		but all any some each every more most other than then there here they them their one two let lets please make makes made
		need needs want use uses used using add also just now new get got set out off about after before between same only very
		file files code work works working task project team decision decided agreed decide fix fixed check run show tell look see
		для или что как это этот эта эти того этого при под над без про если когда где куда кто чем чего чему какой какая какое какие
		каком какую зачем почему нет есть был была было были быть будет будем надо нужно можно нельзя уже еще ещё только также тоже
		все всё всех они она оно его мне нам нас вам вас мой мои наш наша наши наше твой свой себя так там тут здесь вот даже
		после перед между через чтобы пока потом сейчас теперь очень один одна одно два раз ли бы же давай давайте пожалуйста
		сделай сделать делать делаем посмотри проверь проверить покажи расскажи скажи добавь добавить исправь исправить напиши
		файл файла файле файлы код кода коде работа работы задача задачи задачу проект проекта проекте команда команды
		решение решения решили решено договорились хочу использовать используем использует новый новая новое новые`) {
		m[w] = true
	}
	return m
}()

// hintMaxWords bounds the words of one text.
const hintMaxWords = 40

// hintWords are the words of a text that may tell its topic, without their endings: enough to
// match other forms of a word in Russian and English.
func hintWords(text string) []string {
	var out []string
	for _, w := range hintWordRx.FindAllString(strings.ToLower(text), -1) {
		if hintStop[w] {
			continue
		}
		r := []rune(w)
		switch n := len(r); {
		case r[0] <= 'z' && n <= 6:
			if n > 3 && r[n-1] == 's' && r[n-2] != 's' {
				r = r[:n-1]
			}
		case n > 6:
			r = r[:6]
		case n > 3:
			r = r[:n-1]
		}
		if w = string(r); !slices.Contains(out, w) {
			out = append(out, w)
		}
		if len(out) == hintMaxWords {
			break
		}
	}
	return out
}

// wordScore is the closeness of a decision by words: the share of the words it has in common with
// the text, of the shorter of the two; the session card can raise it. One common word is a chance
// unless the text has no other.
func wordScore(text, card, decision []string) float64 {
	common := func(a []string) (n int) {
		for _, w := range a {
			if slices.ContainsFunc(decision, func(x string) bool { return sameWord(w, x) }) {
				n++
			}
		}
		return n
	}
	share := func(n int, a []string) float64 {
		if n == 0 {
			return 0
		}
		return math.Min(1, float64(n)/float64(max(min(len(a), len(decision)), 2)))
	}
	t, c := common(text), common(card)
	if t == 0 || (t == 1 && c < 2 && len(text) > 1) {
		return 0
	}
	st := share(t, text)
	return math.Max(st, (1-cardWeight)*st+cardWeight*share(c, card))
}

func sameWord(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	return a == b || strings.HasPrefix(b, a) && utf8.RuneCountInString(a) >= 4
}

// hintLines returns the lines of the decisions ids for the block of session's prompt and records
// them as shown: at most HintConfig.Max, as they are now, not shown before, within room bytes.
func (s *Service) hintLines(ctx context.Context, tx pgx.Tx, session string, ids []int64, room int) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ds, err := queryDecisions(ctx, tx, `id = ANY($1) AND `+knowledgeActive+` AND NOT EXISTS (SELECT 1 FROM knowledge_seen v
		WHERE v.session_id=$2 AND v.knowledge_id=knowledge.id) ORDER BY array_position($1, id)`, ids, session)
	if err != nil {
		return nil, err
	}
	lines := []string{"Team decisions on this topic (one that no longer holds: team_remember with supersedes):"}
	room -= len(lines[0]) + 1
	var shown []int64
	for _, d := range ds {
		line := s.decisionLine(d, hintRunes)
		if len(shown) == s.cfg.Hints.Max || len(line)+1 > room {
			break
		}
		room -= len(line) + 1
		lines, shown = append(lines, line), append(shown, d.ID)
	}
	if len(shown) == 0 {
		return nil, nil
	}
	return lines, markSeen(ctx, tx, session, shown)
}

func (s *Service) decisionLine(d *decision, runes int) string {
	return fmt.Sprintf("- #%d [%s, %s] %s", d.ID, oneLine(d.User, nameRunes), ago(s.now(), d.TS), oneLine(d.Text, runes))
}

func markSeen(ctx context.Context, q db, session string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO knowledge_seen(session_id, knowledge_id) SELECT $1, id FROM knowledge WHERE id = ANY($2)
		ON CONFLICT DO NOTHING`, session, ids)
	return err
}

// latestDecisions are the decisions of a session's digest: those of its card first, then the latest.
func latestDecisions(ctx context.Context, q db, repo, task string) ([]*decision, error) {
	like := []string{}
	if !trivialTask(task) {
		for _, t := range branchTopics(task) {
			like = append(like, `(^|[^A-Za-z0-9])`+regexp.QuoteMeta(t)+`($|[^A-Za-z0-9_])`)
		}
	} else {
		task = ""
	}
	return queryDecisions(ctx, q, `repo=$1 AND `+knowledgeActive+`
		ORDER BY (($2<>'' AND task=$2) OR task ~* ANY($3) OR text ~* ANY($3)) DESC, id DESC LIMIT $4`, repo, task, like, digestDecisions)
}
