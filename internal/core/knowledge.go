package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/redact"
	"github.com/jackc/pgx/v5"
)

// Decisions, findings and lessons (table knowledge) are never deleted. One is current, or
// replaced by another (superseded_by), or hidden (hidden_at), or marked as a repetition of an
// earlier one (duplicate_of, see embed.go). Only current ones are shown: digest, hints, team_ask,
// handoffs, standup; the search also lists replaced ones, last and marked. A restore makes any of
// them current again. Every change after the recording is a row of knowledge_history.
//
// A repetition follows the decision it repeats: while that one is replaced or hidden, the repetition
// does not come up instead, and recording its text again names that decision. An edit lets the
// repetitions go (see editDecision): the new text does not say what they say.
//
// A replacement is current at the moment it replaces (its row is locked), so the links never form
// a ring. Changes lock the rows they touch in id order, after the lock of the text (lockText).

// knowledgeActive is the condition on table knowledge (no alias) for a current decision.
const knowledgeActive = `duplicate_of IS NULL AND superseded_by IS NULL AND hidden_at IS NULL`

const (
	maxSupersedes  = 20
	reasonRunes    = 300
	historyShown   = 20
	similarShown   = 5
	similarRunes   = 300
	historyOfShown = 100
)

type decision struct {
	ID                                                    int64
	TS                                                    time.Time
	UserKey, User, Repo, Task, SessionID, Kind, Text, Key string
	DuplicateOf, SupersededBy                             *int64
	Hidden                                                bool
}

const decisionCols = `id, ts, user_key, user_name, repo, task, session_id, kind, text, norm_key, duplicate_of, superseded_by, hidden_at IS NOT NULL`

func (d *decision) current() bool { return d.status() == api.StatusCurrent }

func (d *decision) status() string {
	switch {
	case d.Hidden:
		return api.StatusHidden
	case d.SupersededBy != nil:
		return api.StatusReplaced
	case d.DuplicateOf != nil:
		return api.StatusDuplicate
	}
	return api.StatusCurrent
}

func (s *Service) item(d *decision, runes int) api.KnowledgeItem {
	x := api.KnowledgeItem{ID: d.ID, Kind: d.Kind, Text: d.Text, User: d.User, UserKey: d.UserKey, Repo: d.Repo, Task: shownTask(d.Task),
		TS: d.TS.UTC().Format(time.RFC3339), When: ago(s.now(), d.TS), Status: d.status()}
	if runes > 0 {
		x.Text = oneLine(d.Text, runes)
	}
	if d.SupersededBy != nil {
		x.ReplacedBy = *d.SupersededBy
	}
	if d.DuplicateOf != nil {
		x.DuplicateOf = *d.DuplicateOf
	}
	return x
}

func queryDecisions(ctx context.Context, q db, where string, args ...any) ([]*decision, error) {
	rows, err := q.Query(ctx, "SELECT "+decisionCols+" FROM knowledge WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*decision, error) {
		var d decision
		err := r.Scan(&d.ID, &d.TS, &d.UserKey, &d.User, &d.Repo, &d.Task, &d.SessionID, &d.Kind, &d.Text, &d.Key,
			&d.DuplicateOf, &d.SupersededBy, &d.Hidden)
		return &d, err
	})
}

// lockDecisions locks decisions and returns those that exist, as they are after the lock. Not FOR
// UPDATE: that would also wait for prompts recording what they showed (the foreign key of
// knowledge_seen), and they for it, up to a deadlock. An edit does wait for them all the same: text
// is part of the unique index (user_key, repo, text), so the UPDATE that changes it takes the full
// row lock (FOR UPDATE).
func lockDecisions(ctx context.Context, q db, ids []int64) (map[int64]*decision, error) {
	ds, err := queryDecisions(ctx, q, "id = ANY($1) ORDER BY id FOR NO KEY UPDATE", ids)
	out := map[int64]*decision{}
	for _, d := range ds {
		out[d.ID] = d
	}
	return out, err
}

// lockText makes writers of one normalised text in a repository wait for each other: "is it
// already recorded" and the write that follows are atomic.
func lockText(ctx context.Context, q db, repo, key string) error {
	_, err := q.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int4, hashtext($2))", knowledgeLockClass, repo+"\n"+key)
	return err
}

// newDecision is what addKnowledge records.
type newDecision struct {
	key, name, repo, task, sid, kind, text string
	// origin: "" recorded on purpose, "auto" taken from a turn summary, "agreement" an accepted proposal
	origin     string
	supersedes []int64
}

// recorded is what became of a newDecision: ID is 0 when nothing was stored, and Existing is then
// the decision that says it already (it may be replaced or hidden). Current is the decision that
// now holds the text, new or not (0: the existing one is not current).
type recorded struct {
	ID, Current int64
	Existing    *decision
	Replaced    []int64
}

// addKnowledge stores a decision with its search document and feed event. A text already recorded
// in the repository, by anyone, is not stored again: the first author stays the author. One that
// was replaced or hidden does not come back by being recorded again, except by an agreement, which
// is a fresh consent, and by a text that replaces its own replacement (the team went back).
//
// With supersedes the decision, new or already recorded, replaces those: all or nothing.
func (s *Service) addKnowledge(ctx context.Context, q db, n newDecision) (recorded, error) {
	var out recorded
	n.text = knowledgeText(n.text)
	nk := decisionKey(n.text)
	if err := lockText(ctx, q, n.repo, nk); err != nil {
		return out, err
	}
	targets := slices.Clone(n.supersedes)
	slices.Sort(targets)
	targets = slices.Compact(targets)
	if len(targets) > maxSupersedes {
		return out, errf(http.StatusBadRequest, "supersedes: at most %d decisions at once", maxSupersedes)
	}
	var old *decision
	var locked map[int64]*decision
	for {
		// a repetition stands for the decision it repeats
		var found, same int64
		err := q.QueryRow(ctx, `SELECT id, COALESCE((SELECT o.id FROM knowledge o WHERE o.id=knowledge.duplicate_of), id) FROM knowledge
			WHERE repo=$1 AND norm_key=$2 ORDER BY (`+knowledgeActive+`) DESC, id LIMIT 1`, n.repo, nk).Scan(&found, &same)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
		if found == 0 && len(targets) == 0 {
			break
		}
		if locked, err = lockDecisions(ctx, q, append(slices.Clone(targets), found, same)); err != nil {
			return out, err
		}
		if f := locked[found]; found != 0 && (f == nil || f.Key != nk) {
			continue // edited before the lock was granted: it says something else now
		} else if same != found && (f.DuplicateOf == nil || *f.DuplicateOf != same) {
			continue // the decision it repeated was edited meanwhile: it stands for itself
		}
		old = locked[same]
		break
	}
	for _, id := range targets {
		t := locked[id]
		switch {
		case t == nil:
			return out, errf(http.StatusNotFound, "supersedes: no such decision #%d; nothing was recorded", id)
		case t.Repo != n.repo:
			return out, errf(http.StatusBadRequest, "supersedes: decision #%d belongs to another repository (%s); nothing was recorded", id, orDash(t.Repo))
		case old != nil && old.ID == id:
			return out, errf(http.StatusBadRequest, "supersedes: the text is decision #%d itself; nothing was recorded", id)
		case t.Hidden:
			return out, errf(http.StatusConflict, "supersedes: decision #%d is hidden, there is nothing to replace; nothing was recorded", id)
		case t.SupersededBy != nil && (old == nil || *t.SupersededBy != old.ID):
			return out, errf(http.StatusConflict, "supersedes: decision #%d was already replaced by #%d; look at that one first; nothing was recorded", id, *t.SupersededBy)
		case t.DuplicateOf != nil:
			return out, errf(http.StatusConflict, "supersedes: decision #%d repeats #%d: name that one; nothing was recorded", id, *t.DuplicateOf)
		}
	}
	revived := false
	if old != nil && !old.current() {
		back := n.origin == "agreement"
		if len(targets) > 0 && !back {
			last, err := lastReplacement(ctx, q, old.ID)
			if err != nil {
				return out, err
			}
			if old.Hidden || !slices.Contains(targets, last) {
				return out, errf(http.StatusConflict, "supersedes: the text is decision #%d, which is %s; restore it first, or name what replaced it; nothing was recorded",
					old.ID, statusText(old))
			}
			back = true
		}
		if back {
			if err := s.makeCurrent(ctx, q, n, old, ""); err != nil {
				return out, err
			}
			revived = true
		}
	}
	var toReplace []*decision
	for _, id := range targets {
		if locked[id].SupersededBy == nil { // else: a repeated request, already done
			toReplace = append(toReplace, locked[id])
		}
	}
	tag := n.kind
	if len(toReplace) > 0 {
		var ids []string
		for _, t := range toReplace {
			ids = append(ids, fmt.Sprintf("#%d", t.ID))
		}
		tag += ", replaces " + strings.Join(ids, ", ")
	}
	feed := redact.String("[" + tag + "] " + n.text)
	if old == nil {
		err := q.QueryRow(ctx, `WITH k AS (INSERT INTO knowledge(user_key,user_name,repo,task,session_id,kind,text,norm_key,origin)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$9,$10) ON CONFLICT (user_key,repo,text) DO NOTHING RETURNING id),
			d AS (INSERT INTO docs(user_key,repo,source,ref,text) SELECT $1,$3,$6,k.id::text,$7 FROM k),
			e AS (INSERT INTO events(session_id,user_key,user_name,repo,task,kind,text,meta)
			      SELECT $5,$1,$2,$3,$4,'knowledge',$8,jsonb_build_object('knowledge_id',k.id) FROM k)
			SELECT id FROM k`,
			n.key, n.name, n.repo, n.task, n.sid, n.kind, n.text, feed, nk, n.origin).Scan(&out.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, nil
		} else if err != nil {
			return out, err
		}
		out.Current = out.ID
	} else {
		if revived {
			out.ID = old.ID
		} else {
			out.Existing = old
		}
		if revived || old.current() {
			out.Current = old.ID
		}
		if revived || len(toReplace) > 0 {
			if _, err := s.addEvent(ctx, q, n.sid, n.key, n.name, n.repo, n.task, "knowledge", feed,
				map[string]any{"knowledge_id": old.ID}); err != nil {
				return out, err
			}
		}
	}
	out.Replaced = targets
	if len(toReplace) == 0 {
		return out, nil
	}
	var ids []int64
	for _, t := range toReplace {
		ids = append(ids, t.ID)
		if err := s.addHistory(ctx, q, n, t, api.ActionReplace, n.text, out.Current, ""); err != nil {
			return out, err
		}
	}
	// the replacement is there on purpose now: it is never marked as a repetition (embed.go)
	if _, err := q.Exec(ctx, `UPDATE knowledge SET superseded_by = CASE WHEN id=$2 THEN NULL ELSE $2 END,
		origin = CASE WHEN id=$2 AND origin='auto' THEN '' ELSE origin END WHERE id = ANY($1) OR id=$2`, ids, out.Current); err != nil {
		return out, err
	}
	return out, s.syncDecisions(ctx, q, ids)
}

func statusText(d *decision) string {
	switch {
	case d.Hidden:
		return "hidden"
	case d.SupersededBy != nil:
		return fmt.Sprintf("replaced by #%d", *d.SupersededBy)
	case d.DuplicateOf != nil:
		return fmt.Sprintf("a repetition of #%d", *d.DuplicateOf)
	}
	return "current"
}

// lastReplacement follows the replacements of a decision to the last one (id itself: none).
func lastReplacement(ctx context.Context, q db, id int64) (int64, error) {
	var last int64
	err := q.QueryRow(ctx, `WITH RECURSIVE c(id, next) AS (SELECT id, superseded_by FROM knowledge WHERE id=$1
		UNION SELECT k.id, k.superseded_by FROM knowledge k JOIN c ON k.id=c.next) SELECT id FROM c WHERE next IS NULL`, id).Scan(&last)
	return last, err
}

func (s *Service) addHistory(ctx context.Context, q db, by newDecision, d *decision, action, text string, other int64, reason string) error {
	_, err := q.Exec(ctx, `INSERT INTO knowledge_history(knowledge_id,repo,user_key,user_name,session_id,action,old_text,new_text,old_key,other_id,reason)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10,0),$11)`,
		d.ID, d.Repo, by.key, by.name, by.sid, action, d.Text, text, d.Key, other, reason)
	return err
}

// makeCurrent undoes the hiding and the replacement of a locked decision.
func (s *Service) makeCurrent(ctx context.Context, q db, by newDecision, d *decision, reason string) error {
	if _, err := q.Exec(ctx, `UPDATE knowledge SET superseded_by=NULL, hidden_at=NULL, duplicate_of=NULL,
		origin=CASE WHEN origin='auto' THEN '' ELSE origin END WHERE id=$1`, d.ID); err != nil {
		return err
	}
	if err := s.addHistory(ctx, q, by, d, api.ActionRestore, "", 0, reason); err != nil {
		return err
	}
	return s.syncDecisions(ctx, q, []int64{d.ID})
}

// syncDecisions brings what is copied from decisions in line with them: their search documents
// (team_ask) and the handoffs of the sessions that recorded them.
func (s *Service) syncDecisions(ctx context.Context, q db, ids []int64) error {
	if _, err := q.Exec(ctx, `DELETE FROM docs USING knowledge k WHERE k.id = ANY($1) AND docs.source=k.kind AND docs.ref=k.id::text`, ids); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO docs(user_key,repo,source,ref,text,orig_user_key)
		SELECT user_key, repo, kind, id::text, text, orig_user_key FROM knowledge WHERE id = ANY($1) AND `+knowledgeActive, ids); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE handoffs h SET decisions = `+handoffDecisionsSQL("h.session_id", "$2")+`
		WHERE h.session_id IN (SELECT session_id FROM knowledge WHERE id = ANY($1) AND session_id <> '')`, ids, handoffDecisions)
	return err
}

// handoffDecisionsSQL is the current decisions a session recorded, newest first.
func handoffDecisionsSQL(session, limit string) string {
	return `ARRAY(SELECT text FROM knowledge WHERE session_id=` + session + ` AND ` + knowledgeActive + ` ORDER BY id DESC LIMIT ` + limit + `)`
}

// Revise edits, hides or restores a decision. Anyone may (there is no authentication): the author
// stays the author, the history and the feed name who changed it.
func (s *Service) Revise(ctx context.Context, r api.ReviseRequest) (api.ReviseResponse, error) {
	var out api.ReviseResponse
	if err := checkActor(&r.Actor); err != nil {
		return out, err
	}
	if !slices.Contains(api.ReviseActions, r.Action) {
		return out, errf(http.StatusBadRequest, "action must be one of %s", strings.Join(api.ReviseActions, ", "))
	}
	edit := r.Action == api.ActionEdit
	if edit != (strings.TrimSpace(r.Text) != "") {
		return out, errf(http.StatusBadRequest, "text goes with action edit, and only with it")
	}
	text, reason := knowledgeText(r.Text), oneLine(redact.String(r.Reason), reasonRunes)
	err := s.tx(ctx, func(tx pgx.Tx) error {
		out = api.ReviseResponse{}
		if err := s.canon(ctx, tx, &r.Actor, false); err != nil {
			return err
		}
		sid, err := ownedSession(ctx, tx, r.Actor.Key(), clip(r.SessionID, 128))
		if err != nil {
			return err
		}
		by := newDecision{key: r.Actor.Key(), name: r.Actor.Display(), task: clip(r.Task, 200), sid: sid}
		nk := decisionKey(text)
		ids := []int64{r.ID}
		if edit {
			var repo string // never changes
			if err := tx.QueryRow(ctx, "SELECT repo FROM knowledge WHERE id=$1", r.ID).Scan(&repo); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err := lockText(ctx, tx, repo, nk); err != nil {
				return err
			}
			// the repetitions change with it: locked together, in id order
			rows, err := tx.Query(ctx, "SELECT id FROM knowledge WHERE duplicate_of=$1", r.ID)
			if err != nil {
				return err
			}
			repeats, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil {
				return err
			}
			ids = append(ids, repeats...)
		}
		locked, err := lockDecisions(ctx, tx, ids)
		if err != nil {
			return err
		}
		d := locked[r.ID]
		if d == nil {
			return errf(http.StatusNotFound, "no such decision #%d", r.ID)
		}
		var done string
		switch r.Action {
		case api.ActionEdit:
			if !d.current() {
				return errf(http.StatusConflict, "decision #%d is %s: only a current one can be edited; restore it first", d.ID, statusText(d))
			}
			if d.Text == text {
				out.Note = "It already reads so; nothing changed."
				break
			}
			same, err := queryDecisions(ctx, tx, "repo=$1 AND norm_key=$2 AND id<>$3 ORDER BY id LIMIT 1", d.Repo, nk, d.ID)
			if err != nil {
				return err
			}
			if len(same) > 0 {
				return errf(http.StatusConflict, "decision #%d (%s) already says this; hide #%d instead of making them the same", same[0].ID, statusText(same[0]), d.ID)
			}
			if err := s.editDecision(ctx, tx, by, d, text, nk, reason); err != nil {
				return err
			}
			done = "edited"
			d.Text, d.Key = text, nk
		case api.ActionHide:
			if d.Hidden {
				out.Note = "It is hidden already; nothing changed."
				break
			}
			if err := s.hideDecision(ctx, tx, by, d, reason); err != nil {
				return err
			}
			done = "hidden"
			d.Hidden = true
			out.Note = "It is no longer shown to sessions, found by the search or used by team_ask; the feed and its history keep it, and a restore brings it back."
		case api.ActionRestore:
			if d.current() {
				out.Note = "It is current already; nothing changed."
				break
			}
			if err := s.makeCurrent(ctx, tx, by, d, reason); err != nil {
				return err
			}
			done = "restored"
			if d.SupersededBy != nil {
				out.Note = fmt.Sprintf("Decision #%d, which had replaced it, has not changed: if it no longer holds, hide it or replace it too.", *d.SupersededBy)
			}
			d.Hidden, d.SupersededBy, d.DuplicateOf = false, nil, nil
		}
		if out.Changed = done != ""; out.Changed {
			if _, err := s.addEvent(ctx, tx, sid, by.key, by.name, d.Repo, by.task, "knowledge", changeLine(done, by, d, reason),
				map[string]any{"knowledge_id": d.ID}); err != nil {
				return err
			}
		}
		out.Decision = s.item(d, 0)
		return s.touchPerson(ctx, tx, r.Actor)
	})
	return out, err
}

// changeLine is the feed text of a change: "[hidden #5 of Alice, reason: moved] text".
func changeLine(done string, by newDecision, d *decision, reason string) string {
	head := fmt.Sprintf("%s #%d", done, d.ID)
	if d.UserKey != by.key {
		head += " of " + oneLine(d.User, nameRunes)
	}
	if reason != "" {
		head += ", reason: " + oneLine(reason, 100)
	}
	return "[" + head + "] " + d.Text
}

func (s *Service) editDecision(ctx context.Context, tx pgx.Tx, by newDecision, d *decision, text, key, reason string) error {
	// the embedding is of the old text: it is computed again in the background. The column is there
	// only with pgvector
	var vec bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='knowledge' AND column_name='embedding')`).Scan(&vec); err != nil {
		return err
	}
	set := ""
	if vec {
		set = ", embedding=NULL"
	}
	if _, err := tx.Exec(ctx, `UPDATE knowledge SET text=$2, norm_key=$3, origin=CASE WHEN origin='auto' THEN '' ELSE origin END`+set+
		` WHERE id=$1`, d.ID, text, key); err != nil {
		return err
	}
	if err := s.addHistory(ctx, tx, by, d, api.ActionEdit, text, 0, reason); err != nil {
		return err
	}
	ids := []int64{d.ID}
	if key != d.Key { // else only case or punctuation changed: they still repeat it
		// without an embedding they are compared again in the background, after the new text: one that
		// still says the same is marked again
		rows, err := tx.Query(ctx, "UPDATE knowledge SET duplicate_of=NULL"+set+" WHERE duplicate_of=$1 RETURNING id", d.ID)
		if err != nil {
			return err
		}
		repeats, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		ids = append(ids, repeats...)
	}
	// a session that was shown the old text may be shown the new one
	if _, err := tx.Exec(ctx, "DELETE FROM knowledge_seen WHERE knowledge_id=$1 AND session_id<>$2", d.ID, by.sid); err != nil {
		return err
	}
	return s.syncDecisions(ctx, tx, ids)
}

func (s *Service) hideDecision(ctx context.Context, tx pgx.Tx, by newDecision, d *decision, reason string) error {
	if _, err := tx.Exec(ctx, "UPDATE knowledge SET hidden_at=now() WHERE id=$1", d.ID); err != nil {
		return err
	}
	if err := s.addHistory(ctx, tx, by, d, api.ActionHide, "", 0, reason); err != nil {
		return err
	}
	return s.syncDecisions(ctx, tx, []int64{d.ID})
}

// History returns one decision and its changes, oldest first; with id 0 the latest changes in a
// repository (every one when repo is empty), newest first: hidden decisions are found there.
func (s *Service) History(ctx context.Context, id int64, repo string) (api.HistoryResponse, error) {
	out := api.HistoryResponse{Changes: []api.KnowledgeChange{}}
	where, order, args := "h.knowledge_id=$1", "h.id", []any{id, historyOfShown}
	if id != 0 {
		ds, err := queryDecisions(ctx, s.pool, "id=$1", id)
		if err != nil {
			return out, err
		}
		if len(ds) == 0 {
			return out, errf(http.StatusNotFound, "no such decision #%d", id)
		}
		it := s.item(ds[0], 0)
		rows, err := s.pool.Query(ctx, "SELECT id FROM knowledge WHERE superseded_by=$1 ORDER BY id", id)
		if err != nil {
			return out, err
		}
		if it.Replaces, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
			return out, err
		}
		out.Decision = &it
	} else {
		where, order, args = "($1='' OR h.repo=$1)", "h.id DESC", []any{repo, historyShown}
	}
	rows, err := s.pool.Query(ctx, `SELECT h.knowledge_id, h.ts, h.user_name, COALESCE(p.alias_of, h.user_key), h.repo, h.action,
		h.old_text, h.new_text, COALESCE(h.other_id, 0), h.reason FROM knowledge_history h LEFT JOIN people p ON p.user_key=h.user_key
		WHERE `+where+` ORDER BY `+order+` LIMIT $2`, args...)
	if err != nil {
		return out, err
	}
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.KnowledgeChange, error) {
		var c api.KnowledgeChange
		var ts time.Time
		err := r.Scan(&c.DecisionID, &ts, &c.User, &c.UserKey, &c.Repo, &c.Action, &c.Before, &c.After, &c.ReplacedBy, &c.Reason)
		c.TS, c.When = ts.UTC().Format(time.RFC3339), ago(s.now(), ts)
		return c, err
	})
	if cs != nil {
		out.Changes = cs
	}
	return out, err
}

// retiredMark stands for the text of a decision that no longer holds inside an older summary.
const retiredMark = "[a decision that was replaced, edited or hidden since]"

const retiredRunes = 25

// withoutRetired takes the decisions of a person that no longer hold out of texts written while
// they did (session cards, turn summaries, transcripts), for the automatic answer of team_ask.
// Only whole, and only from retiredRunes on: a word or two may be there for another reason.
func withoutRetired(ctx context.Context, q db, user string, texts []string) error {
	rows, err := q.Query(ctx, `SELECT t FROM (
		  SELECT text AS t, repo FROM knowledge WHERE user_key=$1 AND (superseded_by IS NOT NULL OR hidden_at IS NOT NULL)
		  UNION SELECT h.old_text, k.repo FROM knowledge_history h JOIN knowledge k ON k.id=h.knowledge_id WHERE k.user_key=$1 AND h.action='edit') r
		WHERE char_length(t) >= $3 AND strpos($2, t) > 0
		  AND NOT EXISTS (SELECT 1 FROM knowledge WHERE knowledge.repo=r.repo AND knowledge.text=r.t AND `+knowledgeActive+`)
		ORDER BY length(t) DESC`, user, strings.Join(texts, "\n"), retiredRunes)
	if err != nil {
		return err
	}
	old, err := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, t := range old {
		for i := range texts {
			texts[i] = replaceWhole(texts[i], t, retiredMark)
		}
	}
	return err
}

// replaceWhole replaces old in s where it does not begin or end inside a word.
func replaceWhole(s, old, by string) string {
	word := func(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	first, _ := utf8.DecodeRuneInString(old)
	last, _ := utf8.DecodeLastRuneInString(old)
	var b strings.Builder
	from := 0 // of what is not written yet
	for at := 0; old != ""; {
		i := strings.Index(s[at:], old)
		if i < 0 {
			break
		}
		i += at
		end := i + len(old)
		before, _ := utf8.DecodeLastRuneInString(s[:i])
		after, _ := utf8.DecodeRuneInString(s[end:])
		if word(first) && word(before) || word(last) && word(after) {
			_, n := utf8.DecodeRuneInString(s[i:])
			at = i + n
			continue
		}
		b.WriteString(s[from:i])
		b.WriteString(by)
		from, at = end, end
	}
	return b.String() + s[from:]
}

// markReplaced says in the snippets of replaced decisions what replaced them: the last one of the
// chain. In the text, so that clients that do not know the field show it too.
func (s *Service) markReplaced(ctx context.Context, hits []api.SearchHit) error {
	var ids []string
	for _, h := range hits {
		if h.ReplacedBy != 0 {
			ids = append(ids, h.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `WITH RECURSIVE c(start, id, next, text, hidden) AS (
		  SELECT id::text, id, superseded_by, text, hidden_at IS NOT NULL FROM knowledge WHERE id::text = ANY($1)
		  UNION SELECT c.start, k.id, k.superseded_by, k.text, k.hidden_at IS NOT NULL FROM knowledge k JOIN c ON k.id=c.next)
		SELECT start, id, text, hidden FROM c WHERE next IS NULL`, ids)
	if err != nil {
		return err
	}
	var start, text string
	var id int64
	var hidden bool
	_, err = pgx.ForEachRow(rows, []any{&start, &id, &text, &hidden}, func() error {
		for i := range hits {
			h := &hits[i]
			if h.ReplacedBy == 0 || h.ID != start {
				continue
			}
			h.ReplacedBy = id
			by := oneLine(text, 160)
			if hidden {
				by = "hidden since"
			}
			h.Snippet = fmt.Sprintf("[replaced by #%d: %s] %s", id, by, h.Snippet)
		}
		return nil
	})
	return err
}
