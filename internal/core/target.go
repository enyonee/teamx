package core

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Which session a question or an answer reaches (v0.3.6, by topic since v0.4.1).
//
// A question to a person is addressed to one of their sessions. Only that session's inbox
// follower wakes on it and only its teamx block shows it. A session can take a question while it
// is open (not closed by its agent; one closed by Sweep for an idle operator counts while its
// inbox follower still polls) and is not a scheduled run (kind cron); a private session is
// closed for the server. In this order:
//
//  1. a follow-up (a question with a parent) goes to the session that took part in the parent
//     question, as the asking or the asked one;
//  2. the session closest to the topic (topic.go): the card, merge request or branch the question
//     names or the asking session works on, or earlier messages about it; then the repository;
//  3. the session where the person last sent a message (sessions.last_prompt_at, set by a prompt
//     the person typed; not by a wake-up notification or a scheduled run).
//
// With no open session the question has no addressee and nothing shows it until one opens. An
// addressee that closes before the question was shown is replaced by the same rules (retarget).
// One chosen by 1 or 2 that sleeps (neither showed the question nor got it through its inbox
// follower within Config.SleepAfter) hands it over once to the session of rule 3, which is told
// which session was closer. A question that was shown stays where it was shown.
//
// An answer reaches only the session that asked (inbox.from_session, which the MCP server and
// the CLI name). There is no other delivery: when the asking session is unknown (an older
// client) or closed, the answer wakes no one and no teamx block shows it; it stays in the inbox
// (team_inbox, `teamx inbox`).

// followRefresh: a follower poll records itself at most this often.
const followRefresh = time.Minute

// sessionOpen is the condition on sessions s (user_key $1, liveness cutoff $2) that can take a
// question: open and not a scheduled run. sessionEnd clears follow_at, and followPoll does not
// record a poll of a session closed by its agent.
const sessionOpen = `s.user_key=$1 AND s.kind<>'cron' AND (s.status='active' OR s.follow_at > $2)`

// sessionOrder orders the sessions that can take a question: the latest prompt of the person
// first; sessions without one after, the latest heartbeat first.
const sessionOrder = `s.last_prompt_at DESC NULLS LAST, s.heartbeat_at DESC, s.id`

// targetTask is the task recorded with a question: a default branch says nothing about the work.
func targetTask(t string) string {
	t = strings.TrimSpace(t)
	if trivialTask(t) {
		return ""
	}
	return t
}

// lastUsed returns the first open session of user in sessionOrder ("": none).
func (s *Service) lastUsed(ctx context.Context, q db, user string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT s.id FROM sessions s WHERE `+sessionOpen+` ORDER BY `+sessionOrder+` LIMIT 1`,
		user, s.now().Add(-liveWindow)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// candidates lists the open sessions of user in sessionOrder with what they are about. It reads
// their earlier messages, so it is called only to choose an addressee anew, not on every request.
func (s *Service) candidates(ctx context.Context, q db, user string) ([]candidate, error) {
	rows, err := q.Query(ctx, `SELECT s.id, s.repo, s.task, concat_ws(E'\n', s.goal, s.plan, s.progress) FROM sessions s
		WHERE `+sessionOpen+` ORDER BY `+sessionOrder+` LIMIT 50`, user, s.now().Add(-liveWindow))
	if err != nil {
		return nil, err
	}
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
		var c candidate
		var text string
		err := r.Scan(&c.id, &c.repo, &c.branch, &text)
		c.work = append(branchTopics(c.branch), textTopics(text, c.repo)...)
		return c, err
	})
	if err != nil || len(cs) < 2 { // nothing to choose between
		return cs, err
	}
	at := map[string]int{}
	for i, c := range cs {
		at[c.id] = i
	}
	// a question merely addressed to a session says nothing about it: an answered one does
	var sid, repo, branch, text string
	rows, err = q.Query(ctx, `SELECT sid, repo, task, left(question, 4000) || E'\n' || left(COALESCE(answer, ''), 4000) FROM (SELECT * FROM (
		  SELECT id, from_session AS sid, repo, task, question, answer FROM inbox WHERE from_user=$1 AND from_session = ANY($2)
		  UNION ALL
		  SELECT id, target_session, repo, task, question, answer FROM inbox WHERE to_user=$1 AND target_session = ANY($2)
		    AND answer IS NOT NULL) a ORDER BY id DESC LIMIT 200) m`, user, slices.Collect(maps.Keys(at)))
	if err != nil {
		return nil, err
	}
	_, err = pgx.ForEachRow(rows, []any{&sid, &repo, &branch, &text}, func() error {
		c := &cs[at[sid]]
		c.talked = append(append(c.talked, branchTopics(branch)...), textTopics(text, repo)...)
		return nil
	})
	return cs, err
}

// threadSession returns the session of user that took part in question parent, as the asking or
// the asked one ("": none that can take a question now).
func (s *Service) threadSession(ctx context.Context, q db, user string, parent int64) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT s.id FROM inbox i JOIN sessions s ON s.id IN (i.from_session, i.target_session)
		WHERE i.id=$3 AND `+sessionOpen+` ORDER BY `+sessionOrder+` LIMIT 1`,
		user, s.now().Add(-liveWindow), parent).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ownedSession returns id when it names a session of user ("" otherwise).
func ownedSession(ctx context.Context, q db, user, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	var owner string
	err := q.QueryRow(ctx, "SELECT user_key FROM sessions WHERE id=$1", id).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) || owner != user {
		return "", nil
	}
	return id, err
}

// followPoll records a poll of session's inbox follower. A session closed by its agent stays
// closed; one closed by Sweep for an idle operator (ended_at = heartbeat_at) still follows.
// A session of another person is refused; an unknown one is not recorded.
func (s *Service) followPoll(ctx context.Context, q db, user, session string) error {
	var owner string
	err := q.QueryRow(ctx, "SELECT user_key FROM sessions WHERE id=$1", session).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if owner != user {
		return errf(http.StatusForbidden, "session belongs to another user")
	}
	now := s.now()
	_, err = q.Exec(ctx, `UPDATE sessions SET follow_at=$2 WHERE id=$1
		AND (status='active' OR ended_at=heartbeat_at) AND (follow_at IS NULL OR follow_at < $3)`,
		session, now, now.Add(-followRefresh))
	return err
}

// retarget addresses user's questions not shown yet that have no addressee or one that can no
// longer take them, and hands those of a sleeping addressee over (see above). awake is the session
// that makes the request: it does not sleep. It writes only what changes, and only while the
// question is still where it was read, so a question being shown at the same moment stays.
func (s *Service) retarget(ctx context.Context, q db, user, awake string) error {
	now := s.now()
	rows, err := q.Query(ctx, `SELECT * FROM (SELECT i.id, COALESCE(i.target_session, '') AS target, i.question, i.repo, i.task,
		  COALESCE((SELECT f.goal FROM sessions f WHERE f.id=i.from_session), '') AS goal,
		  EXISTS (SELECT 1 FROM sessions s WHERE s.id=i.target_session AND `+sessionOpen+`) AS open,
		  i.topic_session=i.target_session AND i.woken_at IS NULL AND i.target_session<>$4
		    AND COALESCE(i.routed_at, i.ts) < now() - make_interval(secs => $5) AS sleeps
		FROM inbox i WHERE i.to_user=$1 AND i.status='pending' AND i.expires_at > $3) x WHERE NOT open OR sleeps`,
		user, now.Add(-liveWindow), now, awake, s.cfg.SleepAfter.Seconds())
	if err != nil {
		return err
	}
	type item struct {
		id     int64
		target string
		topic  topic
		open   bool
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var x item
		var question, repo, task, goal string
		var sleeps *bool
		err := r.Scan(&x.id, &x.target, &question, &repo, &task, &goal, &x.open, &sleeps)
		x.topic = newTopic(question, repo, task, goal)
		return x, err
	})
	if err != nil || len(items) == 0 {
		return err
	}
	last, err := s.lastUsed(ctx, q, user)
	if err != nil {
		return err
	}
	var cs []candidate
	if last != "" && slices.ContainsFunc(items, func(x item) bool { return !x.open }) {
		if cs, err = s.candidates(ctx, q, user); err != nil {
			return err
		}
	}
	for _, x := range items {
		if x.open {
			if last != "" && last != x.target {
				_, err = q.Exec(ctx, `UPDATE inbox SET target_session=$2, routed_at=now()
					WHERE id=$1 AND status='pending' AND target_session=$3 AND woken_at IS NULL`, x.id, last, x.target)
			}
		} else if to, onTopic := x.topic.closest(cs); to != x.target {
			_, err = q.Exec(ctx, `UPDATE inbox SET target_session=NULLIF($2, ''), topic_session=CASE WHEN $4 THEN $2 END,
				routed_at=now(), woken_at=NULL
				WHERE id=$1 AND status='pending' AND COALESCE(target_session, '')=$3`, x.id, to, x.target, onTopic)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Woken records that the inbox follower of a session gets its open questions now (id: one of
// them, 0: all) and prints them, so that they stay with it (see retarget).
func (s *Service) Woken(ctx context.Context, session string, id int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE inbox SET woken_at=now() WHERE target_session=$1 AND ($2::bigint=0 OR id=$2)
		AND status='pending' AND woken_at IS NULL`, session, id)
	return err
}
